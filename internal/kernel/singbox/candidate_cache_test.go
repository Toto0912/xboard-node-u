package singbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/sagernet/sing-box/include"
	"github.com/sagernet/sing-box/option"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAuditRouteOrderAndGrammar(t *testing.T) {
	n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t), Routes: []model.RouteRule{{Action: "block", Match: []string{"unit.test"}}, {Action: "resolve", Match: []string{"unit.test"}, ActionValue: "127.0.0.1:53"}}}
	custom := M{"route": M{"rules": []M{{"domain": "unit.test", "action": "reject"}}}, "dns": M{"servers": []M{{"type": "local", "tag": "original"}}}}
	built := buildWithCustom(config.KernelConfig{}, n, testUsers, kernel.TLSCert{}, custom)
	rules := built["route"].(M)["rules"].([]M)
	t.Logf("first=%v next=%v input DNS servers now=%d", rules[0]["action"], rules[1]["action"], len(custom["dns"].(M)["servers"].([]M)))
	if rules[0]["action"] != "reject" {
		t.Fatal("order differs")
	}
	sb := New(config.KernelConfig{})
	for _, m := range []string{"*.geosite:cn", "geosite:cn", "*.example.test"} {
		n.Routes[1].Match = []string{m}
		_, e := sb.effectiveOptions(include.Context(context.Background()), n, testUsers, kernel.TLSCert{})
		t.Logf("match=%s accepted=%v", m, e == nil)
		if (e == nil) != (m != "*.geosite:cn") {
			t.Fatal(e)
		}
	}
}
func TestAuditSlowPreparationAndDiskCache(t *testing.T) {
	payload := buildTestSRS(t, option.DefaultHeadlessRule{Domain: []string{"audit.test"}})
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var mode atomic.Int32
	var calls atomic.Int32
	mirror := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if mode.Load() == 1 {
			once.Do(func() { close(started) })
			<-release
		}
		if mode.Load() == 2 {
			http.NotFound(w, r)
			return
		}
		w.Write(payload)
	}))
	defer mirror.Close()
	oldURL := sagerNetGeoSiteRuleSetBaseURL
	sagerNetGeoSiteRuleSetBaseURL = mirror.URL + "/"
	defer func() { sagerNetGeoSiteRuleSetBaseURL = oldURL }()
	dir := t.TempDir()
	mk := func() *SingBox {
		s := New(config.KernelConfig{ConfigDir: dir, LogLevel: "error"})
		s.ruleSetTimeout = 2 * time.Second
		s.publicClient = func(d time.Duration, _ http.RoundTripper) *http.Client {
			return &http.Client{Transport: mirror.Client().Transport, Timeout: d}
		}
		return s
	}
	base := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t)}
	target := *base
	target.Routes = []model.RouteRule{{Match: []string{"geosite:qa"}, Action: "block"}}
	sb := mk()
	if e := sb.Start(base, testUsers, kernel.TLSCert{}); e != nil {
		t.Fatal(e)
	}
	defer sb.Stop()
	mode.Store(1)
	done := make(chan error, 1)
	go func() { done <- sb.Reload(&target, testUsers, kernel.TLSCert{}) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("mirror unseen")
	}
	wait := make(chan bool, 1)
	go func() { wait <- sb.IsRunning() }()
	blocked := false
	select {
	case <-wait:
	case <-time.After(100 * time.Millisecond):
		blocked = true
	}
	close(release)
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	t.Logf("IsRunning waited for held download=%v", blocked)
	if blocked {
		t.Fatal("no waiting")
	}
	sb.Stop()
	mode.Store(2)
	sb2 := mk()
	if e := sb2.Start(base, testUsers, kernel.TLSCert{}); e != nil {
		t.Fatal(e)
	}
	defer sb2.Stop()
	next := target
	next.ServerPort = freeTestPort(t)
	c := calls.Load()
	e := sb2.Reload(&next, testUsers, kernel.TLSCert{})
	t.Logf("nonhot first remote: mirror calls=%d preparation error=%v", calls.Load()-c, errors.Is(e, kernel.ErrResourcePreparation))
	if e != nil || calls.Load() != c {
		t.Fatal("non-hot observation differs")
	}
	c = calls.Load()
	e = sb2.Reload(&target, testUsers, kernel.TLSCert{})
	t.Logf("hot same stored SRS mirror calls=%d err=%v", calls.Load()-c, e)
	if e != nil || calls.Load() != c {
		t.Fatal("hot cache missed")
	}
}
func TestAuditMissingResolverServer(t *testing.T) {
	for _, panel := range []bool{false, true} {
		d := t.TempDir()
		cfg := M{"dns": M{"servers": []M{{"type": "local", "tag": "original"}}}, "route": M{"default_domain_resolver": M{"strategy": "ipv4_only"}}}
		data, _ := json.Marshal(cfg)
		f := filepath.Join(d, "custom.json")
		if e := os.WriteFile(f, data, 0600); e != nil {
			t.Fatal(e)
		}
		s := New(config.KernelConfig{CustomConfig: f, ConfigDir: d})
		n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t)}
		if panel {
			n.Routes = []model.RouteRule{{Match: []string{"unit.test"}, Action: "resolve", ActionValue: "127.0.0.1:53"}}
		}
		_, e := s.effectiveOptions(include.Context(context.Background()), n, testUsers, kernel.TLSCert{})
		t.Logf("panel=%v error=%v", panel, e)
		if e == nil || !strings.Contains(fmt.Sprint(e), "empty domain_resolver.server") {
			t.Fatal(e)
		}
	}
}
