// Package testconsul provides loopback DNS fixtures for framework tests.
package testconsul

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

const PodUid = "test-pod-uid"
const suffix = ".consul.svc.cluster.local"

var (
	services    sync.Map
	nextService atomic.Uint64
)

func Target(service string, index int) string {
	return fmt.Sprintf("agent-%d.%s.", index, service)
}

func init() {
	// The test executable installs the resolver once, before Kitex may start retry workers.
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(_ context.Context, _, _ string) (net.Conn, error) {
		client, server := net.Pipe()
		go reply(server)
		return client, nil
	}}
}

// Use advertises the provided loopback HTTP endpoints as independent Consul Pods.
func Use(t testing.TB, addresses ...string) string {
	t.Helper()
	service := fmt.Sprintf("consul-%d%s", nextService.Add(1), suffix)
	query := "_http._tcp." + service + "."
	records := make([]dnsmessage.Resource, 0, len(addresses))
	for i, address := range addresses {
		_, rawPort, err := net.SplitHostPort(strings.TrimPrefix(address, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		port, err := strconv.ParseUint(rawPort, 10, 16)
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, dnsmessage.Resource{
			Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(query), Class: dnsmessage.ClassINET},
			Body:   &dnsmessage.SRVResource{Port: uint16(port), Target: dnsmessage.MustNewName(Target(service, i))},
		})
	}
	services.Store(query, records)
	t.Cleanup(func() { services.Delete(query) })
	return service
}

func reply(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	var size uint16
	if binary.Read(conn, binary.BigEndian, &size) != nil {
		return
	}
	raw := make([]byte, size)
	if _, err := io.ReadFull(conn, raw); err != nil {
		return
	}
	var request dnsmessage.Message
	if request.Unpack(raw) != nil || len(request.Questions) != 1 {
		return
	}
	question := request.Questions[0]
	response := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: request.ID, Response: true, RecursionAvailable: true},
		Questions: request.Questions,
	}
	switch {
	case question.Type == dnsmessage.TypeSRV:
		if records, ok := services.Load(question.Name.String()); ok {
			response.Answers = records.([]dnsmessage.Resource)
		}
	case question.Type == dnsmessage.TypeA && strings.HasSuffix(question.Name.String(), suffix+"."):
		response.Answers = []dnsmessage.Resource{{
			Header: dnsmessage.ResourceHeader{Name: question.Name, Class: dnsmessage.ClassINET},
			Body:   &dnsmessage.AResource{A: [4]byte{127, 0, 0, 1}},
		}}
	}
	encoded, err := response.Pack()
	if err == nil {
		_, _ = conn.Write(binary.BigEndian.AppendUint16(nil, uint16(len(encoded))))
		_, _ = conn.Write(encoded)
	}
}
