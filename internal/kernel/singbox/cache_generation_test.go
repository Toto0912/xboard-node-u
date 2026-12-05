package singbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/experimental/cachefile"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/service"
)

type cacheGate struct {
	ch   chan struct{}
	once sync.Once
}

func newCacheGate() *cacheGate { return &cacheGate{ch: make(chan struct{})} }
func (g *cacheGate) open()     { g.once.Do(func() { close(g.ch) }) }
func TestReloadPreservesBackgroundRuleSetOnDisk(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		nextSecond, invalidDNS bool
	}{
		{name: "same-second"}, {name: "next-second", nextSecond: true}, {name: "reject-incompatible-dns", invalidDNS: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			readyOld, readyCandidate, readyBarrier := newCacheGate(), newCacheGate(), newCacheGate()
			sendOld, sendCandidate, sendBarrier := newCacheGate(), newCacheGate(), newCacheGate()
			sentCandidate := newCacheGate()
			body := func(tag string) []byte {
				if tc.invalidDNS && tag == "refresh" {
					return []byte(`{"version":3,"rules":[{"ip_cidr":["192.0.2.1/32"]}]}`)
				}
				return []byte(fmt.Sprintf(`{"version":3,"rules":[{"domain":[%q]}]}`, tag+".example"))
			}
			var calls atomic.Int32
			mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var ready, send *cacheGate
				var tag string
				switch r.URL.Path {
				case "/hold":
					ready, send, tag = readyBarrier, sendBarrier, "independent"
				case "/qa":
					i := calls.Add(1)
					if i == 1 {
						ready, send, tag = readyOld, sendOld, "refresh"
					} else if i == 2 {
						ready, send, tag = readyCandidate, sendCandidate, "candidate"
					} else {
						w.Header().Set("ETag", "refresh")
						w.Write(body("refresh"))
						return
					}
				default:
					http.NotFound(w, r)
					return
				}
				ready.open()
				select {
				case <-r.Context().Done():
					return
				case <-send.ch:
				}
				w.Header().Set("ETag", tag)
				_, _ = w.Write(body(tag))
				if tag == "candidate" {
					sentCandidate.open()
				}
			}))
			dir := t.TempDir()
			f := filepath.Join(dir, "config.json")
			seed := filepath.Join(dir, "qa-seed.json")
			if err := os.WriteFile(seed, body("bootstrap"), 0600); err != nil {
				t.Fatal(err)
			}
			write := func(initial bool) {
				qa := M{"type": "remote", "format": "source", "tag": "qa", "url": mirror.URL + "/qa"}
				if !initial || tc.invalidDNS {
					qa["update_interval"] = "2s"
				}
				sets := []M{qa}
				if initial {
					qa["initial_path"] = seed
				} else {
					sets = append(sets, M{"type": "remote", "format": "source", "tag": "barrier", "url": mirror.URL + "/hold"})
				}
				cfg := M{"route": M{"rule_set": sets, "rules": []M{{"rule_set": "qa", "action": "reject"}}}}
				if tc.invalidDNS && !initial {
					cfg["dns"] = M{"servers": []M{{"type": "udp", "tag": "resolver", "server": "127.0.0.1"}}, "rules": []M{{"rule_set": "qa", "query_type": "A", "action": "route", "server": "resolver"}}}
				}
				content, err := json.Marshal(cfg)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(f, content, 0600); err != nil {
					t.Fatal(err)
				}
			}
			s := New(config.KernelConfig{ConfigDir: dir, CustomConfig: f, LogLevel: "error"})
			s.ruleSetTimeout = 8 * time.Second
			defer func() { sendCandidate.open(); sendOld.open(); sendBarrier.open(); s.Stop(); mirror.Close() }()
			write(true)
			n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t)}
			if err := s.Start(n, testUsers, kernel.TLSCert{}); err != nil {
				t.Fatal(err)
			}
			cache := service.FromContext[adapter.CacheFile](s.ctx)
			if cache == nil {
				t.Fatal("missing disk cache")
			}
			await := func(g *cacheGate, which string) {
				t.Helper()
				select {
				case <-g.ch:
				case <-time.After(3 * time.Second):
					t.Fatalf("waiting for %s", which)
				}
			}
			await(readyOld, "live updater")
			write(false)
			done := make(chan error, 1)
			go func() { done <- s.Reload(n, testUsers, kernel.TLSCert{}) }()
			await(readyCandidate, "candidate fetch")
			await(readyBarrier, "second candidate resource")
			// Deliver the two ordinary HTTP responses in a known order.
			start := time.Now().Truncate(time.Second).Add(time.Second + 50*time.Millisecond)
			time.Sleep(time.Until(start))
			sendCandidate.open()
			await(sentCandidate, "candidate response")
			gap := 110 * time.Millisecond
			if tc.nextSecond {
				gap += time.Second
			}
			time.Sleep(gap)
			sendOld.open()
			deadline := time.Now().Add(2 * time.Second)
			var refreshed time.Time
			for {
				rec := cache.LoadRuleSet("qa")
				if rec != nil && rec.LastEtag == "refresh" && bytes.Equal(rec.Content, body("refresh")) {
					refreshed = rec.LastUpdated
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("live updater did not write the refresh to disk")
				}
				time.Sleep(2 * time.Millisecond)
			}
			liveRouter := service.FromContext[adapter.Router](s.ctx)
			assertLive := func(stage string) {
				t.Helper()
				set, ok := liveRouter.RuleSet("qa")
				if !ok {
					t.Fatal(stage, "missing rule set")
				}
				if tc.invalidDNS {
					if !set.Metadata().ContainsIPCIDRRule {
						t.Fatal(stage, "active IP rule lost")
					}
					return
				}
				if !set.Match(&adapter.InboundContext{Domain: "refresh.example"}) || set.Match(&adapter.InboundContext{Domain: "candidate.example"}) {
					t.Fatalf("%s: online rules do not match refreshed content", stage)
				}
			}
			assertLive("before publication")
			sendBarrier.open()
			err := <-done
			if tc.invalidDNS {
				if !errors.Is(err, kernel.ErrResourcePreparation) || !strings.Contains(err.Error(), "validate refreshed rules") {
					t.Fatalf("expected rejection during final DNS validation, got %v", err)
				}
				if service.FromContext[adapter.Router](s.ctx) != liveRouter {
					t.Fatal("live router was replaced after rejection")
				}
				assertLive("after failed DNS validation")
				limit := time.Now().Add(4 * time.Second)
				for calls.Load() < 3 && time.Now().Before(limit) {
					time.Sleep(10 * time.Millisecond)
				}
				if calls.Load() < 3 {
					t.Fatal("old updater did not resume after rejection")
				}
				t.Log("kept original router and resumed its periodic refresh after DNS validation error", err)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			assertLive("first query after reload")
			if calls.Load() != 2 {
				t.Fatalf("fresh rules required a third request: %d", calls.Load())
			}
			t.Log("first post-reload lookup matched fresh rules before the third request")
			s.Stop()
			logger := log.NewNOPFactory().Logger()
			scope := adapter.NewScope(context.Background(), logger)
			readBack := cachefile.New(scope.Context(), logger, option.CacheFileOptions{Enabled: true, Path: filepath.Join(dir, "cache.db")})
			if err := readBack.Start(adapter.StartStateInitialize, scope); err != nil {
				t.Fatal(err)
			}

			r := readBack.LoadRuleSet("qa")
			if r == nil {
				t.Fatal("missing reopened record")
			}
			t.Logf("real Start/Reload, candidate HTTP 200 then active refresh HTTP 200, persisted before candidate commit=refresh after close/reopen=%s body=%s, requests=%d", r.LastEtag, r.Content, calls.Load())
			if r.LastEtag != "refresh" || !bytes.Equal(r.Content, body("refresh")) || !r.LastUpdated.Equal(refreshed) {
				t.Fatal("fresh disk record lost")
			}
			if err := scope.Close(); err != nil {
				t.Fatal(err)
			}
			mirror.Close()
			if err := s.Start(n, testUsers, kernel.TLSCert{}); err != nil {
				t.Fatal("offline restart", err)
			}
			set, ok := service.FromContext[adapter.Router](s.ctx).RuleSet("qa")
			if !ok || !set.Match(&adapter.InboundContext{Domain: "refresh.example"}) || set.Match(&adapter.InboundContext{Domain: "candidate.example"}) {
				t.Fatal("offline instance did not use refreshed rules")
			}
			t.Log("offline restart used refreshed rule content")
		})
	}
}
