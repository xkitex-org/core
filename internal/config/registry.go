package config

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	registryEnv = "X_KITEX_REGISTRY"
	podUidEnv   = "POD_UID"
)

func registrySettings(lookup func(string) (string, bool)) (service, podUid string, err error) {
	for _, legacy := range []string{"X_CONSUL_ADDR", "X_CONSUL_AGENT_ADDR"} {
		if _, exists := lookup(legacy); exists {
			return "", "", fmt.Errorf("core: %s is no longer supported; use %s", legacy, registryEnv)
		}
	}
	raw, _ := lookup(registryEnv)
	service = strings.ToLower(strings.TrimSuffix(raw, "."))
	labels := strings.Split(service, ".")
	if len(labels) < 4 || labels[2] != "svc" || !validDnsName(service) {
		return "", "", fmt.Errorf("core: %s must be a Kubernetes Headless Service FQDN (service.namespace.svc.cluster-domain)", registryEnv)
	}
	podUid, _ = lookup(podUidEnv)
	if strings.TrimSpace(podUid) == "" {
		return "", "", fmt.Errorf("core: %s must be set from Kubernetes metadata.uid", podUidEnv)
	}
	return service, podUid, nil
}

func validDnsName(name string) bool {
	if len(name) == 0 || len(name) > 253 {
		return false
	}
	for _, label := range strings.Split(name, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, ch := range label {
			if ch != '-' && (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') {
				return false
			}
		}
	}
	return true
}

func discoverAgents(ctx context.Context, service, podUid string) ([]string, error) {
	discoveryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, records, err := net.DefaultResolver.LookupSRV(discoveryCtx, "http", "tcp", service+".")
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("core: resolve _http._tcp.%s: %w", service, err)
	}
	addresses := agentAddresses(service, podUid, records)
	if len(addresses) == 0 {
		return nil, fmt.Errorf("core: _http._tcp.%s has no Pod endpoints for that Headless Service", service)
	}
	return addresses, nil
}

func agentAddresses(service, podUid string, records []*net.SRV) []string {
	type candidate struct {
		address string
		rank    [sha256.Size]byte
	}
	var candidates []candidate
	seen := make(map[string]struct{}, len(records))
	for _, record := range records {
		host := strings.ToLower(strings.TrimSuffix(record.Target, "."))
		pod, ok := strings.CutSuffix(host, "."+service)
		if !ok || strings.Contains(pod, ".") || !validDnsName(pod) || record.Port == 0 {
			continue
		}
		address := net.JoinHostPort(host+".", strconv.Itoa(int(record.Port)))
		if _, exists := seen[address]; exists {
			continue
		}
		seen[address] = struct{}{}
		candidates = append(candidates, candidate{address, sha256.Sum256([]byte(podUid + "\x00" + address))})
	}
	slices.SortFunc(candidates, func(a, b candidate) int {
		if order := slices.Compare(b.rank[:], a.rank[:]); order != 0 {
			return order
		}
		return strings.Compare(a.address, b.address)
	})
	addresses := make([]string, len(candidates))
	for i, item := range candidates {
		addresses[i] = item.address
	}
	return addresses
}
