package config

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"go.chaoxizhongzhi.com/xkitex/core/internal/testconsul"
)

func TestRegistryRejectsManualAddressAndLegacyVariables(t *testing.T) {
	const service = "consul-server.consul.svc.cluster.local"
	for _, raw := range []string{
		"127.0.0.1", "::1", "consul-server", "consul-server.consul",
		service + ":8500", "https://" + service, "consul-server-0." + service,
		"http://user:secret-value@" + service,
	} {
		values := map[string]string{registryEnv: raw, podUidEnv: testconsul.PodUid}
		if _, _, err := registrySettings(lookup(values)); err == nil || strings.Contains(err.Error(), "secret-value") {
			t.Fatalf("invalid registry accepted or leaked: %v", err)
		}
	}
	for _, name := range []string{"X_CONSUL_ADDR", "X_CONSUL_AGENT_ADDR"} {
		for _, legacy := range []string{"", "127.0.0.1:8500"} {
			values := map[string]string{registryEnv: service, podUidEnv: testconsul.PodUid, name: legacy}
			if _, _, err := registrySettings(lookup(values)); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("legacy environment accepted: %s", name)
			}
		}
	}
	values := map[string]string{registryEnv: strings.ToUpper(service) + ".", podUidEnv: testconsul.PodUid}
	if got, _, err := registrySettings(lookup(values)); err != nil || got != service {
		t.Fatalf("valid registry was not normalized: %q %v", got, err)
	}
}

func TestCandidateOrderIsStableAndIsolatedToService(t *testing.T) {
	const service = "consul-server.consul.svc.example.internal"
	records := []*net.SRV{
		{Target: "server-0." + service + ".", Port: 8500},
		{Target: "server-1." + service + ".", Port: 8500},
		{Target: "server-1." + service + ".", Port: 8500},
		{Target: service + ".", Port: 8500},
		{Target: "outside.other.consul.svc.example.internal.", Port: 8500},
		{Target: "multi.label." + service + ".", Port: 8500},
		{Target: "server-2." + service + ".", Port: 0},
	}
	want := agentAddresses(service, "uid-1", records)
	if len(want) != 2 {
		t.Fatalf("accepted invalid or duplicate endpoints: %v", want)
	}
	slices.Reverse(records)
	if got := agentAddresses(service, "uid-1", records); !slices.Equal(want, got) {
		t.Fatalf("DNS answer order changed Pod choice: %v vs %v", want, got)
	}
	choices := make(map[string]struct{})
	for i := range 32 {
		ordered := agentAddresses(service, fmt.Sprintf("uid-%d", i), records)
		choices[ordered[0]] = struct{}{}
	}
	if len(choices) != 2 {
		t.Fatal("different Pod UIDs did not spread across the candidates")
	}
}

func TestConfigFallbackOnlyOnConnectionFailure(t *testing.T) {
	for _, mode := range []string{"connection refused", "permission error", "configuration error"} {
		t.Run(mode, func(t *testing.T) {
			var servers [2]*httptest.Server
			var hits [2]atomic.Int32
			var preferred int
			for i := range servers {
				servers[i] = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hits[i].Add(1)
					if i == preferred {
						switch mode {
						case "permission error":
							w.WriteHeader(http.StatusForbidden)
							return
						case "configuration error":
							_ = json.NewEncoder(w).Encode([]map[string]any{{"Value": []byte("invalid: [")}})
							return
						}
					}
					body := "service: {port: 9088}"
					if r.URL.Path == "/v1/kv/config/zmall/product/application.yaml" {
						body = "imports: [config/zmall/shared/service.yaml]"
					}
					_ = json.NewEncoder(w).Encode([]map[string]any{{"Value": []byte(body)}})
				}))
				t.Cleanup(servers[i].Close)
			}
			env := environment(t, servers[0].URL, servers[1].URL)
			registry := env[registryEnv]
			first, second := testconsul.Target(registry, 0), testconsul.Target(registry, 1)
			candidates := agentAddresses(registry, env[podUidEnv], []*net.SRV{
				{Target: first, Port: uint16(servers[0].Listener.Addr().(*net.TCPAddr).Port)},
				{Target: second, Port: uint16(servers[1].Listener.Addr().(*net.TCPAddr).Port)},
			})
			if strings.HasPrefix(candidates[0], second+":") {
				preferred = 1
			}
			if mode == "connection refused" {
				servers[preferred].Close()
			}
			settings, err := Load(context.Background(), lookup(env))
			defer settings.CloseConsul()
			if mode == "connection refused" {
				if err != nil || settings.Port != 9088 || hits[preferred].Load() != 0 || hits[1-preferred].Load() != 2 {
					t.Fatalf("did not read complete configuration from the healthy Agent: port=%d error=%v", settings.Port, err)
				}
			} else if err == nil || hits[preferred].Load() != 1 || hits[1-preferred].Load() != 0 {
				t.Fatalf("startup did not stop on a permission or configuration error: %v", err)
			}
		})
	}
}
