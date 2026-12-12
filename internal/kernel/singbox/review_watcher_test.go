package singbox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/sagernet/sing-box/adapter"
	nativeRoute "github.com/sagernet/sing-box/route"
	"github.com/sagernet/sing/service"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
)

func reviewWrite(t *testing.T, path, name string) {
	t.Helper()
	if err := os.WriteFile(path+".new", []byte(warmBody(name)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

func reviewMatches(s *SingBox, tag, domain string) bool {
	set, ok := s.box.Router().RuleSet(tag)
	return ok && set.Match(&adapter.InboundContext{Domain: domain})
}
func reviewWait(s *SingBox, tag, domain string, timeout time.Duration) bool {
	until := time.Now().Add(timeout)
	for time.Now().Before(until) {
		if reviewMatches(s, tag, domain) {
			return true
		}
		time.Sleep(time.Millisecond * 5)
	}
	return false
}

func TestReviewWatcher(t *testing.T) {
	for _, tc := range []string{"editDuringFetch", "missingSiblingDirectory", "mixedPause", "unreadableSiblingDirectory"} {
		t.Run(tc, func(t *testing.T) {
			if tc == "unreadableSiblingDirectory" && (runtime.GOOS != "linux" || os.Geteuid() == 0) {
				t.Skip("requires unprivileged Linux")
			}
			dir := t.TempDir()
			path := filepath.Join(dir, "local.json")
			sibling := filepath.Join(dir, "sibling")
			if err := os.Mkdir(sibling, 0700); err != nil {
				t.Fatal(err)
			}
			siblingFile := filepath.Join(sibling, "other.json")
			reviewWrite(t, path, "old.example")
			reviewWrite(t, siblingFile, "other.example")
			if tc == "unreadableSiblingDirectory" {
				if err := os.Chmod(sibling, 0111); err != nil {
					t.Fatal(err)
				}
				defer os.Chmod(sibling, 0700)
			}
			arrived, release := make(chan struct{}, 1), make(chan struct{})
			mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case arrived <- struct{}{}:
				default:
				}
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				_, _ = w.Write([]byte(warmBody("mirror.example")))
			}))
			defer mirror.Close()
			sets := []M{
				{"type": "local", "tag": "local", "format": "source", "path": path},
				{"type": "local", "tag": "sibling", "format": "source", "path": siblingFile},
				{"type": "local", "tag": "alias", "format": "source", "path": path},
				{"type": "remote", "tag": "wait", "format": "source", "url": mirror.URL + "/delayed", "update_interval": "24h"},
			}
			cfg := M{"experimental": M{"cache_file": M{"enabled": false}}, "route": M{"rule_set": sets, "rules": []M{{"rule_set": []string{"local", "sibling", "alias", "wait"}, "action": "reject"}}}}
			data, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			custom := filepath.Join(dir, "custom.json")
			if err := os.WriteFile(custom, data, 0600); err != nil {
				t.Fatal(err)
			}
			node := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t)}
			origin := ruleEchoProxy(t, node)
			checkTraffic := func(block string) {
				t.Helper()
				for _, host := range []string{"new.example", "old.example", "allowed.example", "allow.example"} {
					before := origin.Load()
					conn, err := ruleDial(node, host)
					if err == nil {
						err = ruleEcho(conn)
						conn.Close()
					}
					echoed := err == nil
					count := origin.Load() - before
					t.Logf("disk blocks %s, probe %s, echo=%t, proxyHits=%d", block, host, echoed, count)
					if echoed != (host != block) || (echoed && count != 1) || (!echoed && count != 0) {
						t.Errorf("stale route for %s", host)
					}
				}
			}
			s := New(config.KernelConfig{ConfigDir: dir, CustomConfig: custom, LogLevel: "error"})
			done := make(chan error, 1)
			go func() { done <- s.Start(node, testUsers, kernel.TLSCert{}) }()
			defer s.Stop()
			var released bool
			defer func() {
				if !released {
					close(release)
				}
			}()
			select {
			case <-arrived:
			case err := <-done:
				t.Fatalf("premature finish %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("no request")
			}
			t.Log("remote fetch blocked after local construction")
			switch tc {
			case "editDuringFetch":
				reviewWrite(t, path, "new.example")
			case "missingSiblingDirectory":
				if err := os.Rename(sibling, sibling+".away"); err != nil {
					t.Fatal(err)
				}
			}
			t.Log("disk change complete, releasing remote fetch")
			close(release)
			released = true
			if err := <-done; err != nil {
				t.Fatalf("start: %v", err)
			}
			if !reviewMatches(s, "wait", "mirror.example") {
				t.Fatal("remote missing")
			}
			if tc == "editDuringFetch" {
				checkTraffic("new.example")
				got := reviewMatches(s, "local", "new.example") && reviewMatches(s, "alias", "new.example")
				old := reviewMatches(s, "local", "old.example")
				t.Logf("startup disk=new; in memory new=%v old=%v", got, old)
				if !got || old {
					t.Error("missed atomic edit while remote download was in progress")
				}
			}
			u := s.box.Router().(*nativeRoute.Router).CurrentRuleSetUpdater()
			if tc == "mixedPause" {
				u.Pause()
			}
			reviewWrite(t, path, "allowed.example")
			got := reviewWait(s, "local", "allowed.example", 1200*time.Millisecond)
			alias := reviewMatches(s, "alias", "allowed.example")
			if !alias && got {
				alias = reviewWait(s, "alias", "allowed.example", 300*time.Millisecond)
			}
			t.Logf("subsequent change to healthy path local=%v alias=%v", got, alias)
			checkTraffic("allowed.example")
			if !got || !alias {
				t.Error("healthy paths no longer watched")
			}
			if tc == "mixedPause" {
				u.Start()
				u.Start()
				reviewWrite(t, path, "resumed.example")
				if !reviewWait(s, "alias", "resumed.example", time.Second) {
					t.Error("missed update after resume")
				}
			}
			if tc == "missingSiblingDirectory" || tc == "unreadableSiblingDirectory" {
				if !reviewMatches(s, "sibling", "other.example") {
					t.Fatal("lost last good snapshot")
				}
				if tc == "missingSiblingDirectory" {
					reviewWrite(t, filepath.Join(sibling+".away", "other.json"), "new.example")
				} else {
					if err := os.WriteFile(siblingFile, []byte(warmBody("new.example")), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if tc == "missingSiblingDirectory" {
					if err := os.Rename(sibling+".away", sibling); err != nil {
						t.Fatal(err)
					}
				}
				if tc == "unreadableSiblingDirectory" {
					if err := os.Chmod(sibling, 0700); err != nil {
						t.Fatal(err)
					}
				}

				t.Log("directory restored, waiting without another save")
				if !reviewWait(s, "sibling", "new.example", 5*time.Second) {
					t.Fatal("automatic recovery failed")
				}
				ruleProbe(t, node, origin, "new.example", false)
				reviewWrite(t, siblingFile, "old.example")
				if !reviewWait(s, "sibling", "old.example", 2*time.Second) {
					t.Fatal("recovered watcher missed next edit")
				}
				ruleProbe(t, node, origin, "old.example", false)
				ruleProbe(t, node, origin, "new.example", true)
				aliasesHealthy := reviewMatches(s, "alias", "allowed.example") && reviewMatches(s, "local", "allowed.example")
				if !aliasesHealthy {
					t.Fatal("lost healthy aliases")
				}
				ruleProbe(t, node, origin, "allowed.example", false)
			}

		})
	}
}

// Exercise ReplaceRouting directly so the HTTP barrier is inside the candidate,
// after local construction, rather than in the node's earlier download preflight.
func TestLocalRoutingPublication(t *testing.T) {
	dir := t.TempDir()
	local := func(tag, path string) M {
		return M{"type": "local", "format": "source", "tag": tag, "path": filepath.Join(dir, path)}
	}
	servers := func(tag, ip string) M {
		return M{"type": "hosts", "tag": tag, "predefined": M{"new.example": ip, "old.example": ip}}
	}
	cfg := M{"dns": M{"servers": []M{servers("base", "192.0.2.1"), servers("hit", "192.0.2.2")}, "rules": []M{{"rule_set": "dns-only", "query_type": "A", "action": "route", "server": "hit"}}},
		"route": M{"default_domain_resolver": "base", "rule_set": []M{local("dns-only", "old.json"), local("block", "old.json")}, "rules": []M{{"rule_set": "block", "action": "reject"}}}}
	reviewWrite(t, filepath.Join(dir, "old.json"), "old.example")
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "route.json")
	if err = os.WriteFile(file, b, 0600); err != nil {
		t.Fatal(err)
	}
	n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t)}
	hits := ruleEchoProxy(t, n)
	s := New(config.KernelConfig{ConfigDir: dir, CustomConfig: file, LogLevel: "error"})
	if err = s.Start(n, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	conn, err := ruleDial(n, "new.example")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err = ruleEcho(conn); err != nil {
		t.Fatal(err)
	}
	probe := func(host string, allow bool) {
		t.Helper()
		before := hits.Load()
		ruleProbe(t, n, hits, host, allow)
		delta := hits.Load() - before
		t.Logf("probe %s echo=%t proxyHits=%d", host, allow, delta)
		if allow && delta != 1 {
			t.Fatal("unexpected proxy hit count")
		}
	}
	router := s.box.Router().(*nativeRoute.Router)
	query := func(host, want string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		result, err := service.FromContext[adapter.DNSRouter](s.ctx).Exchange(ctx, new(dns.Msg).SetQuestion(host+".", dns.TypeA), adapter.DNSQueryOptions{DisableCache: true})
		if err != nil || result == nil || len(result.Answer) != 1 || result.Answer[0].(*dns.A).A.String() != want {
			t.Fatalf("DNS %s want %s, got %v %v", host, want, result, err)
		}
	}
	for _, tc := range []string{"dns-conflict", "process", "cancel", "publish"} {
		t.Run(tc, func(t *testing.T) {
			path := filepath.Join(dir, tc+".json")
			reviewWrite(t, path, "old.example")
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(entered)
				<-release
				_, _ = w.Write([]byte(warmBody("remote.example")))
			}))
			defer mirror.Close()
			defer unblock()
			opts, err := parseOptions(s.ctx, M{"route": M{"rule_set": []M{local("block", tc+".json"), local("dns-only", tc+".json"), {"type": "remote", "tag": "wait", "format": "source", "url": mirror.URL}},
				"rules": []M{{"rule_set": "block", "action": "reject"}, {"action": "route", "outbound": "echo"}}}})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- router.ReplaceRouting(ctx, *opts.Route, s.downloadPolicy(n, opts), nil) }()
			select {
			case <-entered:
			case err := <-done:
				t.Fatalf("early return %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			probe("old.example", false)
			probe("new.example", true)
			query("old.example", "192.0.2.2")
			switch tc {
			case "process", "dns-conflict":
				data := `{"version":3,"rules":[{"ip_cidr":"192.0.2.1/32"}]}`
				if tc == "process" {
					data = `{"version":3,"rules":[{"process_name":"test"}]}`
				}
				if err = os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			case "cancel":
				cancel()
			default:
				reviewWrite(t, path, "new.example")
			}
			unblock()
			err = <-done
			t.Logf("candidate %s result %v", tc, err)
			if tc == "publish" {
				if err != nil {
					t.Fatal(err)
				}
				probe("new.example", false)
				query("new.example", "192.0.2.2")
				query("old.example", "192.0.2.1")
				probe("old.example", true)
				// The route alias is listed first. A DNS rejection must roll back both.
				if err = os.WriteFile(path, []byte(`{"version":3,"rules":[{"ip_cidr":"192.0.2.1/32"}]}`), 0600); err != nil {
					t.Fatal(err)
				}
				time.Sleep(350 * time.Millisecond)
				probe("new.example", false)
				query("new.example", "192.0.2.2")
				reviewWrite(t, path, "old.example")
				for _, tag := range []string{"block", "dns-only"} {
					if !reviewWait(s, tag, "old.example", 2*time.Second) {
						t.Fatal("failed to recover", tag)
					}
				}
				probe("old.example", false)
				probe("new.example", true)
				query("old.example", "192.0.2.2")
				query("new.example", "192.0.2.1")
			} else {
				if err == nil || (tc == "dns-conflict" && !strings.Contains(err.Error(), "validate dns rule")) || (tc == "cancel" && !errors.Is(err, context.Canceled)) || (tc == "process" && !errors.Is(err, nativeRoute.ErrRouteRuntimeChange)) {
					t.Fatalf("unexpected rejection %v", err)
				}
				probe("old.example", false)
				probe("new.example", true)
				query("old.example", "192.0.2.2")
			}
			if err = ruleEcho(conn); err != nil {
				t.Fatal("held session", err)
			}
		})
	}
}
