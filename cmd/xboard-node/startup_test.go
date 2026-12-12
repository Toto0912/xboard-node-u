package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/model"
)

func TestConcurrentStaticNodeFailuresExit(t *testing.T) {
	const configEnv = "XBOARD_TEST_FAILING_STATIC_NODES"
	if path := os.Getenv(configEnv); path != "" {
		root, err := config.LoadRoot(path)
		if err != nil {
			t.Fatal(err)
		}
		runWithReload(root, path)
		return
	}

	// Both children must enter their handshake before the first failure cancels startup.
	var arrivals atomic.Int32
	ready := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/server/handshake" {
			http.NotFound(w, r)
			return
		}
		if arrivals.Add(1) == 2 {
			close(ready)
		}
		select {
		case <-ready:
			http.Error(w, "panel unavailable", http.StatusServiceUnavailable)
		case <-r.Context().Done():
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	data := fmt.Sprintf("panel:\n  url: %q\n  token: test\nnodes:\n  - node_id: 1\n  - node_id: 2\n", server.URL)
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestConcurrentStaticNodeFailuresExit$")
	cmd.Env = append(os.Environ(), configEnv+"="+path)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if ctx.Err() != nil || !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 ||
		arrivals.Load() != 2 || strings.Count(string(out), "node service exited with error") != 2 {
		t.Fatalf("handshakes=%d, exit=%v, deadline=%v\n%s", arrivals.Load(), err, ctx.Err(), out)
	}
}

func TestBindingChecksNativeFileTypes(t *testing.T) {
	for _, tc := range []struct{ kernel, valid, invalid string }{
		{"singbox", "dns: {servers: [{type: local}]}", "dns: {servers: [{type: no-such-dns-type}]}"},
		{"xray", "outbounds: [{protocol: freedom, tag: extra}]", "outbounds: [{protocol: no-such-protocol}]"},
	} {
		t.Run(tc.kernel, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "extra.yml")
			settings := []config.LocalFileSettings{{Instance: "bare", Kernel: config.KernelConfig{Type: tc.kernel, CustomConfig: path}}}
			data, err := json.Marshal(settings)
			if err != nil {
				t.Fatal(err)
			}
			for _, value := range []string{tc.valid, tc.invalid} {
				if err := os.WriteFile(path, []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
				err := checkLocalFiles(bytes.NewReader(data))
				if value == tc.valid && err != nil {
					t.Fatal(err)
				}
				if value == tc.invalid && (err == nil || !strings.Contains(err.Error(), path)) {
					t.Fatalf("expected native parser error naming %s, got %v", path, err)
				}
			}
		})
	}
}

func TestBindingChecksSourceOfReferences(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	f := filepath.Join(dir, "native.json")
	rules := "local.json"
	node := &config.StandaloneNodeConfig{Protocol: "socks", ServerPort: 17001}
	check := func(text string, standalone *config.StandaloneNodeConfig, unknownDir bool, wantError string) {
		t.Helper()
		if err := os.WriteFile(f, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		input, err := json.Marshal([]config.LocalFileSettings{{Kernel: config.KernelConfig{Type: "singbox", CustomConfig: f}, Standalone: standalone, UnknownWorkingDir: unknownDir}})
		if err != nil {
			t.Fatal(err)
		}
		err = checkLocalFiles(bytes.NewReader(input))
		if wantError == "" && err != nil {
			t.Fatal(err)
		}
		if wantError != "" && (err == nil || !strings.Contains(err.Error(), wantError)) {
			t.Fatalf("expected %q, got %v", wantError, err)
		}
	}
	for _, tc := range []struct{ native, tag string }{
		{`{"dns":{"final":"panel-dns"}}`, "panel-dns"},
		{`{"route":{"rules":[{"network":"tcp","outbound":"gone-out"}]}}`, "gone-out"},
		{`{"dns":{"rules":[{"domain":"example.org","action":"evaluate","server":"gone-dns"}]}}`, "gone-dns"},
		{`{"route":{"rules":[{"network":"tcp","action":"resolve","server":"gone-resolver"}]}}`, "gone-resolver"},
		{`{"route":{"rules":[{"rule_set":"gone-set","outbound":"direct"}]}}`, "gone-set"},
		{`{"outbounds":[{"type":"selector","tag":"pick","outbounds":["gone-member"]}]}`, "gone-member"},
		{`{"route":{"final":"panel-out"}}`, "panel-out"},
	} {
		check(tc.native, node, false, tc.tag)
		check(tc.native, nil, false, "") // A panel can contribute these tags at startup.
	}
	const local = `{"route":{"rule_set":[{"type":"local","tag":"local","path":"local.json"}]}}`
	check(local, node, false, rules)
	if err := os.WriteFile(rules, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	check(local, nil, false, rules)
	if err := os.WriteFile(rules, []byte(`{"version":3,"rules":[{"domain":["example.test"]}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	check(local, node, false, "")
	check(local, node, true, "working directory")
}

func TestLocalSettingsValidateListBeforeMerge(t *testing.T) {
	for _, kind := range []string{"singbox", "xray"} {
		route := "route"
		out := `{"type":"direct","tag":"extra"}`
		rule := `{"network":"tcp","outbound":"direct"}`
		if kind == "xray" {
			route = "routing"
			out = `{"protocol":"freedom","tag":"extra"}`
			rule = `{"type":"field","network":"tcp","outboundTag":"direct"}`
		}
		f := filepath.Join(t.TempDir(), "custom.json")
		node := config.LocalFileSettings{Instance: "list-test", Kernel: config.KernelConfig{Type: kind, CustomConfig: f}, Standalone: &config.StandaloneNodeConfig{Protocol: "socks", ServerPort: 1}}
		if kind == "xray" {
			node.Standalone.Protocol = "vless"
		}
		for _, tc := range []struct{ text, issue string }{
			{`{"outbounds":{}}`, "outbounds"}, {`{"outbounds":["bad"]}`, "outbounds[0]"},
			{fmt.Sprintf(`{"%s":{"rules":{}}}`, route), route + ".rules"},
			{fmt.Sprintf(`{"%s":{"rules":[false]}}`, route), route + ".rules[0]"},
			{fmt.Sprintf(`{"outbounds":[],"%s":{"rules":[]}}`, route), ""},
			{fmt.Sprintf(`{"outbounds":[%s],"%s":{"rules":[%s]}}`, out, route, rule), ""},
		} {
			if err := os.WriteFile(f, []byte(tc.text), 0600); err != nil {
				t.Fatal(err)
			}
			err := validateLocalSettings([]config.LocalFileSettings{node})
			if tc.issue == "" && err != nil || tc.issue != "" && (err == nil || !strings.Contains(err.Error(), tc.issue)) {
				t.Fatalf("%s %s: %v", kind, tc.text, err)
			}
		}
	}
}

func TestStandaloneDependencyPreflight(t *testing.T) {
	file := filepath.Join(t.TempDir(), "native.json")
	cfg := config.LocalFileSettings{Instance: "local", Kernel: config.KernelConfig{Type: "singbox", CustomConfig: file}, Standalone: &config.StandaloneNodeConfig{Protocol: "socks", ServerPort: 9081}}
	for _, tc := range []struct{ valid, old, new, diag string }{
		{`{"outbounds":[{"type":"selector","tag":"pick","outbounds":["direct"]}]}`, `["direct"]`, `[]`, `missing tags`},
		{`{"outbounds":[{"type":"urltest","tag":"pick","outbounds":["direct"]}]}`, `["direct"]`, `[]`, `missing tags`},
		{`{"dns":{"servers":[{"type":"udp","server":"127.0.0.1"}]}}`, `"type":"udp"`, `"type":"udp","detour":"direct"`, `empty direct`},
		{`{"http_clients":[{"tag":"mirror"}],"route":{"rule_set":[{"type":"remote","tag":"x","format":"source","url":"https://fixture.invalid/sites.json","http_client":"mirror"}]}}`, `"http_client":"mirror"`, `"http_client":"gone"`, `gone`},
		{`{"http_clients":[{"tag":"mirror"}],"route":{"rule_set":[{"type":"remote","tag":"x","format":"source","url":"https://fixture.invalid/sites.json","http_client":"mirror"}]}}`, `"tag":"mirror"`, `"tag":"mirror","detour":"direct"`, `empty direct`},
		{`{"http_clients":[{"tag":"mirror"}],"route":{"rule_set":[{"type":"remote","tag":"x","format":"source","url":"https://fixture.invalid/sites.json","download_detour":"direct"}]}}`, `"direct"`, `"gone"`, `download_detour`},
		{`{"http_clients":[{"tag":"mirror"}],"route":{"rule_set":[{"type":"remote","tag":"x","format":"source","url":"https://fixture.invalid/sites.json","http_client":"mirror"}]}}`, `"http_client":"mirror"`, `"http_client":{"detour":"direct"}`, `empty direct`},
		{`{"outbounds":[{"type":"selector","tag":"pick","outbounds":["direct"],"default":"direct"}]}`, `"default":"direct"`, `"default":"gone"`, "selector.default"},
		{`{"outbounds":[{"type":"selector","tag":"a","outbounds":["b"]},{"type":"selector","tag":"b","outbounds":["direct"]}]}`, `["direct"]`, `["a"]`, "cycle"},
		{`{"dns":{"servers":[{"type":"local","tag":"one"},{"type":"udp","server":"127.0.0.1","domain_resolver":{"server":"one"}}]}}`, `"server":"one"`, `"server":"gone"`, "domain_resolver"},
		{`{"dns":{"servers":[{"type":"udp","tag":"a","server":"127.0.0.1","domain_resolver":"b"},{"type":"udp","tag":"b","server":"127.0.0.1"}]}}`, `"tag":"b"`, `"tag":"b","domain_resolver":"a"`, "cycle"},
		{`{"dns":{"servers":[{"type":"local","tag":"one"}]},"route":{"default_domain_resolver":"one"}}`, `resolver":"one`, `resolver":"gone`, "default_domain_resolver"},
		{`{"http_clients":[{"tag":"fetch","detour":"direct"}],"route":{"default_http_client":"fetch"}}`, `client":"fetch`, `client":"gone`, "default_http_client"},
		{`{"dns":{"servers":[{"type":"udp","server":"127.0.0.1"}]}}`, `"type":"udp"`, `"type":"udp","detour":"gone"`, "detour"},
		{`{"dns":{"servers":[{"type":"local","tag":"one"}]},"outbounds":[{"type":"direct","tag":"extra","domain_resolver":"one"}]}`, `resolver":"one`, `resolver":"gone`, "domain_resolver"},
	} {
		for _, bad := range []bool{false, true} {
			data := tc.valid
			if bad {
				data = strings.Replace(data, tc.old, tc.new, 1)
			}
			if err := os.WriteFile(file, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			err := validateLocalSettings([]config.LocalFileSettings{cfg})
			if bad && (err == nil || !strings.Contains(err.Error(), tc.diag)) || !bad && err != nil {
				t.Fatalf("%s: %v", data, err)
			}
		}
	}
}

func TestStandaloneRuntimePreflight(t *testing.T) {
	cfg := config.LocalFileSettings{Instance: "bare", Kernel: config.KernelConfig{Type: "singbox"}}
	for _, tc := range []struct {
		node       config.StandaloneNodeConfig
		mode, diag string
	}{
		{config.StandaloneNodeConfig{Protocol: "vless", Network: "tcp"}, "none", ""},
		{config.StandaloneNodeConfig{Protocol: "vless", Network: "xhttp"}, "none", "xhttp"},
		{config.StandaloneNodeConfig{Protocol: "trojan", TLS: 1}, "none", "requires TLS"},
		{config.StandaloneNodeConfig{Protocol: "trojan", TLS: 1}, "self", ""},
		{config.StandaloneNodeConfig{Protocol: "trojan", TLS: 1}, "http", ""},
		{config.StandaloneNodeConfig{Protocol: "trojan", TLS: 1}, "dns", "dns_provider"},
		{config.StandaloneNodeConfig{Protocol: "hysteria", Version: 2, Obfs: "salamander"}, "self", "obfs"},
	} {
		tc.node.ServerPort = 9000
		cfg.Standalone = &tc.node
		cfg.Cert = config.CertConfig{CertMode: tc.mode, Domain: "test.invalid"}
		err := validateLocalSettings([]config.LocalFileSettings{cfg})
		if tc.diag == "" && err != nil || tc.diag != "" && (err == nil || !strings.Contains(err.Error(), tc.diag) || !strings.Contains(err.Error(), "bare")) {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
}

func TestStandaloneExplicitTLS(t *testing.T) {
	for _, kind := range []string{"singbox", "xray"} {
		for _, proto := range []string{"vless", "vmess", "trojan"} {
			n := config.StandaloneNodeConfig{Protocol: proto, ServerPort: 8000, TLS: 1}
			cfg := config.LocalFileSettings{Instance: "bare", Kernel: config.KernelConfig{Type: kind}, Standalone: &n, Cert: config.CertConfig{CertMode: "none", CertFile: "unused.crt", KeyFile: "unused.key"}}
			if err := validateLocalSettings([]config.LocalFileSettings{cfg}); err == nil || !strings.Contains(err.Error(), "cert_mode") {
				t.Fatalf("%s/%s: %v", kind, proto, err)
			}
			cfg.Cert.CertMode = "self"
			if err := validateLocalSettings([]config.LocalFileSettings{cfg}); err != nil {
				t.Fatalf("%s/%s: %v", kind, proto, err)
			}
			for _, mode := range []int{0, 2} {
				n.TLS = mode
				if err := n.ValidateTLSMode(false); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

func TestNativeStartupConstraints(t *testing.T) {
	file := filepath.Join(t.TempDir(), "custom.json")
	cfg := config.LocalFileSettings{Instance: "bare", Kernel: config.KernelConfig{Type: "singbox", CustomConfig: file}, Standalone: &config.StandaloneNodeConfig{Protocol: "socks", ServerPort: 8080}}
	check := func(input, want string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(input), 0600); err != nil {
			t.Fatal(err)
		}
		err := validateLocalSettings([]config.LocalFileSettings{cfg})
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Fatalf("%s: expected %q, got %v", input, want, err)
		}
	}
	for _, kind := range []string{"udp", "tcp", "tls", "https", "quic", "h3"} {
		dns := func(extra string) string {
			return fmt.Sprintf(`{"dns":{"servers":[{"type":"local","tag":"boot"},{"type":"%s","server":"dns.example.test"%s}]},"route":{"default_domain_resolver":"boot"}}`, kind, extra)
		}
		check(dns(""), "domain_resolver")
		check(dns(`,"domain_resolver":{"server":"boot"}`), "")
		check(dns(`,"detour":"direct"`), "empty direct")
	}
	for _, group := range []string{"urltest", "selector"} {
		check(fmt.Sprintf(`{"outbounds":[{"type":"%s","tag":"pool","outbounds":["direct","direct"]}]}`, group), "duplicate tag")
	}
	for _, tc := range []struct{ raw, want string }{
		{`{"outbounds":[{"type":"urltest","outbounds":["direct"],"interval":"45m"}]}`, "idle_timeout"},
		{`{"outbounds":[{"type":"urltest","outbounds":["direct"],"idle_timeout":"1m"}]}`, "interval"},
		{`{"outbounds":[{"type":"urltest","outbounds":["direct"],"interval":"2m","idle_timeout":"2m"}]}`, ""},
		{`{"outbounds":[{"type":"direct","detour":"direct"}]}`, "detour"},
		{`{"outbounds":[{"type":"direct","proxy_protocol":1}]}`, "proxy_protocol"},
		{`{"http_clients":[{"tag":"a","engine":"unknown"}]}`, "engine"},
		{`{"http_clients":[{"tag":"a","domain_resolver":"missing"}]}`, "domain_resolver"},
		{`{"http_clients":[{"tag":"a"},{"tag":"b","domain_resolver":"missing"}]}`, ""},
		{`{"http_clients":[{"tag":"a"},{"tag":"b","domain_resolver":"missing"}],"route":{"default_http_client":"b"}}`, "domain_resolver"},
		{`{"route":{"rule_set":[{"type":"remote","tag":"s","format":"source","url":"https://example.invalid/s.json","http_client":{"domain_resolver":{"server":"missing"}}}]}}`, "domain_resolver"},
	} {
		check(tc.raw, tc.want)
	}
}

func TestEffectiveLocalCertificateInputs(t *testing.T) {
	const secret = "fixture-secret-never-forward"
	dns := config.CertConfig{CertMode: "dns", Domain: "example.test", DNSProvider: " CF ", DNSEnv: map[string]string{"CF_API_TOKEN": secret, "unused": "  "}}
	group := &config.Config{InstanceID: "group", Cert: dns, Nodes: []config.NodeEntry{{NodeID: 4}, {NodeID: 7, Cert: &config.CertConfig{CertMode: "none"}}}}
	check := func(want string) {
		t.Helper()
		settings, err := config.BuildLocalSettings([]*config.Config{group}, ".", nil)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(settings)
		if err != nil || bytes.Contains(raw, []byte(secret)) || bytes.Contains(raw, []byte("unused")) {
			t.Fatal("unsafe preflight metadata")
		}
		err = checkLocalFiles(bytes.NewReader(raw))
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Fatalf("expected %q, got %v", want, err)
		}
	}
	check("")
	group.Nodes[1].Cert = &config.CertConfig{CertMode: "dns", Domain: "example.test", DNSProvider: "cf"}
	check("group node 7")
	group.Nodes[1].Cert = &config.CertConfig{CertMode: "http", Domain: " "}
	check("cert.domain")
	group.Nodes[1].Cert = &config.CertConfig{CertMode: "unknown"}
	check("cert_mode")
	group.Nodes[1].Cert = nil
	group.Cert.DNSEnv["CF_API_TOKEN"] = " "
	check("dns_env")
	group.Cert.DNSProvider = "aws"
	check("")
}

func TestNativeClientInputs(t *testing.T) {
	f := filepath.Join(t.TempDir(), "custom.json")
	n := config.LocalFileSettings{Instance: "bare", Kernel: config.KernelConfig{Type: "singbox", CustomConfig: f}, Standalone: &config.StandaloneNodeConfig{Protocol: "socks", ServerPort: 8181}}
	check := func(raw, field string) {
		t.Helper()
		if err := os.WriteFile(f, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		err := validateLocalSettings([]config.LocalFileSettings{n})
		if err != nil && strings.Contains(err.Error(), "PRIVATE-FIXTURE") {
			t.Fatal("TLS material leaked")
		}
		if field == "" && err != nil || field != "" && (err == nil || !strings.Contains(err.Error(), field)) {
			t.Fatalf("expected %s, got %v", field, err)
		}
	}
	for _, kind := range []string{"udp", "tcp", "tls", "https", "quic", "h3"} {
		check(fmt.Sprintf(`{"dns":{"servers":[{"type":"%s","tag":"missing"}]}}`, kind), ".server")
	}
	for _, tc := range []struct{ raw, want string }{
		{`{"dns":{"servers":[{"type":"https","server":"127.0.0.1","tls":{"min_version":"TLS1.2"}}]}}`, "min_version"},
		{`{"http_clients":[{"tag":"backup","tls":{"certificate":"PRIVATE-FIXTURE"}}]}`, "certificate"},
		{`{"http_clients":[{"tag":"first"},{"tag":"backup","tls":{"certificate":"PRIVATE-FIXTURE"}}]}`, ""},
		{`{"outbounds":[{"type":"http","server":"127.0.0.1","server_port":8888,"tls":{"enabled":true,"engine":"missing"}}]}`, "engine"},
		{`{"outbounds":[{"type":"direct","network_strategy":"fallback","tcp_fast_open":true}]}`, "network_strategy"},
		{`{"outbounds":[{"type":"direct","network_type":["wifi"],"bind_interface":"lo"}]}`, "network_type"},
		{`{"outbounds":[{"type":"direct","network_type":["wifi"],"bind_interface":"lo","fallback_delay":"1s"}]}`, ""},
		{`{"outbounds":[{"type":"direct","network_type":["wifi"],"bind_interface":"lo","fallback_network_type":["cellular"]}]}`, ""},
		{`{"outbounds":[{"type":"selector","tag":"via","outbounds":["direct"]}],"dns":{"servers":[{"type":"udp","server":"127.0.0.1","network_strategy":"fallback","bind_interface":"lo","detour":"via"}]}}`, ""},
	} {
		check(tc.raw, tc.want)
	}
	n.UnknownWorkingDir = true
	check(`{"http_clients":[{"tag":"default","tls":{"certificate_path":"ca.pem"}}]}`, "working directory")
}

func TestLocalClientsAcrossNodeModes(t *testing.T) {
	f := filepath.Join(t.TempDir(), "client.json")
	for _, mode := range []string{"bare", "panel", "machine", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			node := config.LocalFileSettings{Instance: mode, Kernel: config.KernelConfig{Type: "singbox", CustomConfig: f}}
			switch mode {
			case "bare":
				node.Standalone = &config.StandaloneNodeConfig{Protocol: "socks", ServerPort: 8181}
			case "panel":
				node.NodeID = 9
			case "machine":
				node.NodeID = 11
			case "unknown":
				node.SyntaxOnly = true
			}
			const realm = `{"outbounds":[{"type":"hysteria2","tag":"aux","tls":{"enabled":true},"realm":{"server_url":"https://example.invalid","http_client":`
			for _, tc := range []struct{ raw, field string }{
				{`{"http_clients":[{"tag":"first"}],"route":{"default_http_client":"gone"}}`, "gone"},
				{`{"route":{"rule_set":[{"type":"remote","tag":"s","format":"source","url":"https://example.invalid/s.json","http_client":"gone"}]}}`, "gone"},
				{realm + `"gone"}}]}`, "gone"},
				{realm + `{"tls":{"certificate_path":"missing-ca.pem"}}}}]}`, "certificate_path"},
				{realm + `"reader"}}],"http_clients":[{"tag":"first"},{"tag":"reader","tls":{"certificate_path":"missing-ca.pem"}}]}`, "certificate_path"},
				{realm + `"reader"}}],"http_clients":[{"tag":"reader"}]}`, ""},
				{`{"dns":{"servers":[{"type":"https","server":"127.0.0.1","tls":{"certificate_path":"missing-ca.pem"}}]}}`, "certificate_path"},
				{`{"http_clients":[{"tag":"default","tls":{"certificate_path":"missing-ca.pem"}}]}`, "certificate_path"},
				{`{"http_clients":[{"tag":"default"},{"tag":"unused","tls":{"certificate_path":"missing-ca.pem"}}]}`, ""},
				{`{"outbounds":[{"type":"direct","network_strategy":"fallback","bind_interface":"lo"}]}`, "network_strategy"},
				{`{"dns":{"servers":[{"type":"udp","tag":"missing"}]}}`, "server"},
				{`{"route":{"rules":[{"network":"tcp","outbound":"panel-only"}]}}`, "panel-only"},
			} {
				if err := os.WriteFile(f, []byte(tc.raw), 0600); err != nil {
					t.Fatal(err)
				}
				err := validateLocalSettings([]config.LocalFileSettings{node})
				want := tc.field != "" && mode != "unknown" && (tc.field != "panel-only" || mode == "bare")
				if (err != nil) != want || err != nil && !strings.Contains(err.Error(), tc.field) {
					t.Fatalf("%s: %v", tc.raw, err)
				}
			}
		})
	}
}

func TestNativeOutboundRequirements(t *testing.T) {
	cfg := config.LocalFileSettings{Instance: "panel", NodeID: 9, Kernel: config.KernelConfig{Type: "singbox"}}
	for _, kind := range []string{"anytls", "hysteria", "hysteria2", "tuic", "shadowtls", "http", "trojan", "vmess", "vless", "naive"} {
		t.Run(kind, func(t *testing.T) {
			out := map[string]any{"type": kind, "tag": "aux", "server": "127.0.0.1", "server_port": 1443}
			switch kind {
			case "tuic":
				out["uuid"] = "11111111-1111-4111-8111-111111111111"
			case "hysteria":
				out["up_mbps"], out["down_mbps"] = 1, 1
			}
			cfg.Kernel.CustomOutbound = []map[string]any{out}
			check := func(field string) {
				t.Helper()
				err := validateLocalSettings([]config.LocalFileSettings{cfg})
				if field == "" && err != nil || field != "" && (err == nil || !strings.Contains(err.Error(), field) || !strings.Contains(err.Error(), "aux")) {
					t.Fatalf("want %q, got %v", field, err)
				}
			}
			if kind == "naive" && !model.HasNaiveOutbound {
				check("with_naive_outbound")
				return
			}
			field := "tls.enabled"
			switch kind {
			case "http", "trojan", "vmess", "vless":
				field = ""
			}
			check(field)
			out["tls"] = map[string]any{"enabled": false}
			check(field)
			out["tls"] = map[string]any{"enabled": true}
			check("")
			switch kind {
			case "anytls":
				out["tcp_fast_open"] = true
				check("tcp_fast_open")
			case "tuic":
				out["udp_over_stream"] = true
				check("")
				out["udp_relay_mode"] = "native"
				check("udp_relay_mode")
				out["udp_over_stream"] = false
				check("")
			case "hysteria2":
				out["obfs"] = map[string]any{"type": "salamander"}
				check("obfs.password")
				out["obfs"] = map[string]any{"type": "salamander", "password": "test"}
				check("")
			}
		})
	}
}

func TestNativeClientParameters(t *testing.T) {
	const tuic = `"type":"tuic","server":"localhost","uuid":"11111111-1111-4111-8111-111111111111",`
	const hy = `"type":"hysteria","server":"localhost","down_mbps":10,`
	const hy2 = `"type":"hysteria2",`
	const realm = hy2 + `"realm":{"server_url":"https://example.invalid",`
	const gecko = hy2 + `"server":"localhost","obfs":{"type":"gecko","password":"PRIVATE-FIXTURE",`
	for _, tc := range []struct{ options, field string }{
		{tuic + `"congestion_control":"new_reno"`, ""},
		{tuic + `"congestion_control":"bbr2"`, "congestion_control"},
		{`"type":"tuic","server":"localhost","uuid":"PRIVATE-FIXTURE"`, "uuid"},
		{hy + `"up_mbps":0`, "up_mbps"},
		{hy + `"up":"10 Mbps","server_ports":["443:445"]`, ""},
		{hy + `"up_mbps":10,"server_ports":["443-445"]`, "server_ports"},
		{hy2 + `"server":"localhost","server_ports":["443-445"]`, "server_ports"},
		{gecko + `"min_packet_size":1201}`, "min_packet_size"},
		{gecko + `"max_packet_size":511}`, "max_packet_size"},
		{gecko + `"max_packet_size":2048}`, ""},
		{gecko + `"max_packet_size":2049}`, "max_packet_size"},
		{realm + `"ip_version":5}`, "ip_version"},
		{realm + `"ip_version":6,"port_mapping":{"enabled":false}}`, ""},
		{realm + `"ip_version":6,"port_mapping":{"enabled":true}}`, "port_mapping"},
		{realm + `"ip_version":4},"server_port":443`, "server_port"},
		{hy2 + `"realm":{"server_url":"PRIVATE-FIXTURE"}`, "server_url"},
		{`"type":"anytls"`, "server_name"},
	} {
		var out map[string]any
		if err := json.Unmarshal([]byte(`{"tag":"aux","tls":{"enabled":true},`+tc.options+`}`), &out); err != nil {
			t.Fatal(err)
		}
		cfg := config.LocalFileSettings{Instance: "panel", NodeID: 9, Kernel: config.KernelConfig{Type: "singbox", CustomOutbound: []map[string]any{out}}}
		err := validateLocalSettings([]config.LocalFileSettings{cfg})
		if (err != nil) != (tc.field != "") || err != nil && (!strings.Contains(err.Error(), tc.field) || strings.Contains(err.Error(), "PRIVATE-FIXTURE")) {
			t.Errorf("%s: expected %q, got %v", tc.options, tc.field, err)
		}
	}
}
