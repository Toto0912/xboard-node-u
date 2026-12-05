package singbox

import (
	"encoding/json"
	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/service"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestAuditWiFiAndReferences(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "router.json")
	write := func(m M) {
		b, _ := json.Marshal(m)
		if e := os.WriteFile(path, b, 0600); e != nil {
			t.Fatal(e)
		}
	}
	write(M{})
	s := New(config.KernelConfig{CustomConfig: path, ConfigDir: dir, LogLevel: "error"})
	n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t)}
	if e := s.Start(n, testUsers, kernel.TLSCert{}); e != nil {
		t.Fatal(e)
	}
	defer s.Stop()
	old := s.box
	rm := func() int {
		return reflect.ValueOf(s.box).Elem().FieldByName("referenceManager").Elem().FieldByName("rules").Len()
	}
	before := rm()
	write(M{"route": M{"rules": []M{{"wifi_ssid": "qa", "action": "reject"}}}})
	if e := s.Reload(n, testUsers, kernel.TLSCert{}); e != nil {
		t.Fatal(e)
	}
	network := service.FromContext[adapter.NetworkManager](s.ctx)
	r := service.FromContext[adapter.Router](s.ctx)
	t.Logf("same instance=%v needs WiFi=%v reference rules before/after=%d/%d published rules=%d", s.box == old, network.NeedWIFIState(), before, rm(), len(r.Rules()))
	if old == s.box || !network.NeedWIFIState() || before == rm() || len(r.Rules()) != rm() {
		t.Fatal("observation differs")
	}

	// Removing the last platform matcher also rebuilds the platform watcher.
	current := s.box
	write(M{})
	if err := s.Reload(n, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	if s.box == current || service.FromContext[adapter.NetworkManager](s.ctx).NeedWIFIState() {
		t.Fatal("Wi-Fi listener still enabled")
	}
	current = s.box
	write(M{"route": M{"rules": []M{{"type": "logical", "mode": "or", "rules": []M{{"wifi_ssid": "nested"}}, "action": "reject"}}}})
	if err := s.Reload(n, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	if s.box == current || !service.FromContext[adapter.NetworkManager](s.ctx).NeedWIFIState() {
		t.Fatal("nested Wi-Fi condition was missed")
	}
}

func TestHotReloadChangesIdleReferences(t *testing.T) {
	n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t)}
	for _, tag := range []string{"alpha", "beta"} {
		n.CustomOutbounds = append(n.CustomOutbounds, model.OutboundConfig{Tag: tag, Type: "trojan", Extra: M{"server": "127.0.0.1", "server_port": 443, "password": "fixture"}})
	}
	n.Routes = []model.RouteRule{{Match: []string{"example.test"}, Action: "proxy", ActionValue: "alpha"}}
	sb := New(config.KernelConfig{ConfigDir: t.TempDir(), LogLevel: "error"})
	if err := sb.Start(n, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	defer sb.Stop()
	orig := sb.box
	refs := reflect.ValueOf(orig).Elem().FieldByName("referenceManager").Elem()
	check := func(a, b bool) {
		m := service.FromContext[adapter.OutboundManager](sb.ctx)
		for tag, want := range map[string]bool{"alpha": a, "beta": b} {
			out, ok := m.Outbound(tag)
			if !ok {
				t.Fatal(tag)
			}
			v := refs.FieldByName("keepIdle").MapIndex(reflect.ValueOf(out))
			if !v.IsValid() || v.Bool() != want {
				t.Fatalf("%s keepIdle expected %v", tag, want)
			}
		}
	}
	check(true, false)
	next := *n
	next.Routes = []model.RouteRule{{Match: []string{"example.test"}, Action: "proxy", ActionValue: "beta"}}
	if err := sb.Reload(&next, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	if sb.box != orig {
		t.Fatal("unexpected restart")
	}
	check(false, true)
}
