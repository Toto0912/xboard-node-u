package singbox

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	box "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/include"
	nativeRoute "github.com/sagernet/sing-box/route"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
)

func rcSet(path string) M { return M{"type": "local", "tag": "s", "format": "source", "path": path} }
func rcRoute(path string) M {
	return M{"rule_set": []M{rcSet(path)}, "rules": []M{{"rule_set": "s", "action": "reject"}}}
}
func rcSave(t *testing.T, path string, value M) {
	t.Helper()
	content, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path+".next", content, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(path+".next", path); err != nil {
		t.Fatal(err)
	}
}
func TestRecheckProcessAfterPublish(t *testing.T) {
	for _, hot := range []bool{false, true} {
		name := "initial"
		if hot {
			name = "after-route-reload"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			p := filepath.Join(dir, "a.json")
			cfg := filepath.Join(dir, "cfg.json")
			reviewWrite(t, p, "old.example")
			rcSave(t, cfg, M{"route": rcRoute(p)})
			n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t)}
			hits := ruleEchoProxy(t, n)
			s := New(config.KernelConfig{ConfigDir: dir, CustomConfig: cfg, LogLevel: "error"})
			if err := s.Start(n, testUsers, kernel.TLSCert{}); err != nil {
				t.Fatal(err)
			}
			defer s.Stop()
			before := s.box
			router := s.box.Router().(*nativeRoute.Router)
			current := router.CurrentRuleSetUpdater()
			if hot {
				for _, file := range []string{"b.json", "c.json", "d.json"} {
					p = filepath.Join(dir, file)
					reviewWrite(t, p, "old.example")
					rcSave(t, cfg, M{"route": rcRoute(p)})
					if err := s.Reload(n, testUsers, kernel.TLSCert{}); err != nil {
						t.Fatal(err)
					}
					if before != s.box || router.CurrentRuleSetUpdater() == current {
						t.Fatal("no in-place routing reload")
					}
					current = router.CurrentRuleSetUpdater()
				}
			}
			ruleProbe(t, n, hits, "old.example", false)
			ruleProbe(t, n, hits, "new.example", true)
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			rcSave(t, p, M{"version": 3, "rules": []M{{"process_name": filepath.Base(exe)}}})
			set, _ := router.RuleSet("s")
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) && !set.Metadata().ContainsProcessRule {
				time.Sleep(5 * time.Millisecond)
			}
			if !set.Metadata().ContainsProcessRule {
				t.Fatal("process rule not loaded")
			}
			time.Sleep(250 * time.Millisecond)
			if !set.Match(&adapter.InboundContext{ProcessInfo: &adapter.ConnectionOwner{ProcessPath: exe}}) {
				t.Fatal("control match failed")
			}
			start := hits.Load()
			c, e := ruleDial(n, "new.example")
			if e == nil {
				e = ruleEcho(c)
				c.Close()
			}
			t.Logf("hot=%t in-place=%t metadata.process=%t NeedFindProcess=%t echo=%t proxyHitDelta=%d", hot, before == s.box, set.Metadata().ContainsProcessRule, router.NeedFindProcess(), e == nil, hits.Load()-start)
			if !router.NeedFindProcess() || e == nil || hits.Load() != start {
				t.Errorf("process filter not effective for this local test process")
			}
			reviewWrite(t, p, "old.example")
			if !reviewWait(s, "s", "old.example", 3*time.Second) {
				t.Fatal("process removal not applied")
			}
			deadline = time.Now().Add(time.Second)
			for router.NeedFindProcess() && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if router.NeedFindProcess() {
				t.Fatal("last process condition still active")
			}
			ruleProbe(t, n, hits, "new.example", true)
		})
	}
}

func TestRecheckStartupWifi(t *testing.T) {
	for _, late := range []bool{false, true} {
		name := "before-build"
		if late {
			name = "before-start"
		}
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "set.json")
			wifi := M{"version": 3, "rules": []M{{"wifi_ssid": "testwifi"}}}
			if late {
				reviewWrite(t, p, "old.example")
			} else {
				rcSave(t, p, wifi)
			}
			ctx := include.Context(context.Background())
			opts, err := parseOptions(ctx, M{"route": rcRoute(p), "log": M{"disabled": true}})
			if err != nil {
				t.Fatal(err)
			}
			b, err := box.New(box.Options{Context: ctx, Options: opts})
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			if late {
				rcSave(t, p, wifi)
			}
			if err = b.Start(); err != nil {
				t.Fatal(err)
			}
			set, _ := b.Router().RuleSet("s")
			network := b.Network()
			t.Logf("changedAfterNew=%t metadata.wifi=%t NeedWIFIState=%t", late, set.Metadata().ContainsWIFIRule, network.NeedWIFIState())
			if !set.Metadata().ContainsWIFIRule || !network.NeedWIFIState() {
				t.Error("published rule metadata and Wi-Fi state requirement differ")
			}
		})
	}
}

func TestRecheckUnusedWatch(t *testing.T) {
	p := filepath.Join(t.TempDir(), "set.json")
	reviewWrite(t, p, "old.example")
	route := M{"rule_set": []M{rcSet(p)}}
	ctx := include.Context(context.Background())
	opts, err := parseOptions(ctx, M{"route": route, "log": M{"disabled": true}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := box.New(box.Options{Context: ctx, Options: opts})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err = b.Start(); err != nil {
		t.Fatal(err)
	}
	count := func() int {
		c := 0
		entries, _ := os.ReadDir("/proc/self/fd")
		for _, e := range entries {
			v, _ := os.Readlink("/proc/self/fd/" + e.Name())
			if strings.Contains(v, "inotify") {
				c++
			}
		}
		return c
	}
	before := count()
	r := b.Router().(*nativeRoute.Router)
	if err = r.ReplaceRouting(context.Background(), *opts.Route, nil, nil); err != nil {
		t.Fatal(err)
	}
	t.Logf("zero referenced paths, before=%d after=%d", before, count())
	if count() != before {
		t.Errorf("unreferenced directory retained a watcher")
	}
}

func TestWifiRemovedBeforeStartup(t *testing.T) {
	for _, static := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "rules.json")
		rcSave(t, path, M{"version": 3, "rules": []M{{"wifi_ssid": "testwifi"}}})
		route := rcRoute(path)
		if static {
			route["rules"] = append(route["rules"].([]M), M{"wifi_ssid": "static", "action": "reject"})
		}
		ctx := include.Context(context.Background())
		opts, err := parseOptions(ctx, M{"route": route, "log": M{"disabled": true}})
		if err != nil {
			t.Fatal(err)
		}
		b, err := box.New(box.Options{Context: ctx, Options: opts})
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		reviewWrite(t, path, "old.example")
		if err = b.Start(); err != nil {
			t.Fatal(err)
		}
		if b.Network().NeedWIFIState() != static {
			t.Fatalf("static=%t, incorrect Wi-Fi flag", static)
		}
	}
}

func TestProcessUpdateWithoutSearcher(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	rcSave(t, cfg, M{"route": M{}})
	n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t)}
	hits := ruleEchoProxy(t, n)
	s := New(config.KernelConfig{ConfigDir: dir, CustomConfig: cfg, LogLevel: "error"})
	if err := s.Start(n, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	before := s.box
	path := filepath.Join(dir, "after.json")
	reviewWrite(t, path, "old.example")
	rcSave(t, cfg, M{"route": rcRoute(path)})
	if err := s.Reload(n, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	if before != s.box {
		t.Fatal("expected in-place update")
	}
	rcSave(t, path, M{"version": 3, "rules": []M{{"process_name": "unavailable"}}})
	time.Sleep(400 * time.Millisecond)
	if !reviewMatches(s, "s", "old.example") {
		t.Fatal("lost old rule when process lookup unavailable")
	}
	ruleProbe(t, n, hits, "old.example", false)
	ruleProbe(t, n, hits, "new.example", true)
	reviewWrite(t, path, "new.example")
	if !reviewWait(s, "s", "new.example", 3*time.Second) {
		t.Fatal("failed to recover")
	}
	ruleProbe(t, n, hits, "old.example", true)
	ruleProbe(t, n, hits, "new.example", false)
}

// Keep the old update callback in flight until a replacement is visible.
// Closing the retired updater must drain it without changing the new flag.
func TestRetiredProcessCallback(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "old.json")
	cfg := filepath.Join(dir, "config.json")
	reviewWrite(t, path, "old.example")
	rcSave(t, cfg, M{"route": rcRoute(path)})
	n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t)}
	hits := ruleEchoProxy(t, n)
	s := New(config.KernelConfig{ConfigDir: dir, CustomConfig: cfg, LogLevel: "error"})
	if err := s.Start(n, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	r := s.box.Router().(*nativeRoute.Router)
	old, _ := r.RuleSet("s")
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	old.RegisterCallback(func(adapter.RuleSet) { close(entered); <-release })
	rcSave(t, path, M{"version": 3, "rules": []M{{"process_name": "test"}}})
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("no update")
	}
	if !r.NeedFindProcess() {
		t.Fatal("missing initial requirement")
	}
	next := filepath.Join(dir, "next.json")
	reviewWrite(t, next, "new.example")
	rcSave(t, cfg, M{"route": rcRoute(next)})
	done := make(chan error, 1)
	go func() { done <- s.Reload(n, testUsers, kernel.TLSCert{}) }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		set, _ := r.RuleSet("s")
		if set != old {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("replacement did not publish")
		}
		time.Sleep(time.Millisecond)
	}
	if r.NeedFindProcess() {
		t.Error("replacement inherited old flag")
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if r.NeedFindProcess() {
		t.Fatal("old callback changed replacement")
	}
	ruleProbe(t, n, hits, "new.example", false)
	ruleProbe(t, n, hits, "old.example", true)
}

func TestDNSOnlyLocalWatch(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dns.json")
	reviewWrite(t, path, "old.example")
	ctx := include.Context(context.Background())
	route := M{"default_domain_resolver": "local", "rule_set": []M{rcSet(path)}}
	opts, err := parseOptions(ctx, M{"route": route, "dns": M{"servers": []M{{"type": "hosts", "tag": "local", "predefined": M{"new.example": "192.0.2.1"}}}, "rules": []M{{"rule_set": "s", "action": "route", "server": "local"}}}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := box.New(box.Options{Context: ctx, Options: opts})
	if err != nil {
		t.Fatal(err)
	}
	if err = b.Start(); err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	r := b.Router().(*nativeRoute.Router)
	if err = r.ReplaceRouting(ctx, *opts.Route, nil, nil); err != nil {
		t.Fatal(err)
	}
	set, _ := r.RuleSet("s")
	reviewWrite(t, path, "new.example")
	deadline := time.Now().Add(2 * time.Second)
	for !set.Match(&adapter.InboundContext{Domain: "new.example"}) {
		if time.Now().After(deadline) {
			t.Fatal("lost DNS-only watcher")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
