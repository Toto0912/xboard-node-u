package singbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/srs"
	"github.com/sagernet/sing-box/option"
	nativeRoute "github.com/sagernet/sing-box/route"
)

type warmReply struct {
	status     int
	etag, body string
}
type warmRequest struct {
	path, condition string
	reply           chan warmReply
	ctx             context.Context
}
type warmFixture struct {
	t         *testing.T
	mirror    *httptest.Server
	requests  chan warmRequest
	successes atomic.Int32
	node      *model.NodeSpec
	box       *SingBox
	dir       string
	primary   M
}

func warmBody(domain string) string {
	return fmt.Sprintf(`{"version":3,"rules":[{"domain":[%q]}]}`, domain)
}

func newWarmFixture(t *testing.T) *warmFixture {
	t.Helper()
	f := &warmFixture{t: t, dir: t.TempDir(), requests: make(chan warmRequest, 24), node: &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t)}}
	f.mirror = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pending := warmRequest{r.URL.Path, r.Header.Get("If-None-Match"), make(chan warmReply, 1), r.Context()}
		select {
		case f.requests <- pending:
		case <-r.Context().Done():
			return
		}
		select {
		case reply := <-pending.reply:
			if reply.etag != "" {
				w.Header().Set("ETag", reply.etag)
			}
			w.WriteHeader(reply.status)
			if reply.status == 200 {
				f.successes.Add(1)
				_, _ = w.Write([]byte(reply.body))
			}
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(f.mirror.Close)
	seed := filepath.Join(f.dir, "seed.json")
	if err := os.WriteFile(seed, []byte(warmBody("initial.example")), 0600); err != nil {
		t.Fatal(err)
	}
	f.primary = M{"type": "remote", "tag": "primary", "format": "source", "url": f.mirror.URL + "/primary", "initial_path": seed, "update_interval": "300ms"}
	f.box = New(config.KernelConfig{ConfigDir: f.dir, CustomConfig: filepath.Join(f.dir, "custom.json"), LogLevel: "error"})
	t.Cleanup(func() { f.box.Stop() })
	f.config("", nil, nil)
	// Only retry the setup bind. Never replay a handoff or a failed assertion.
	for attempt := 1; ; attempt++ {
		err := f.box.Start(f.node, testUsers, kernel.TLSCert{})
		if err == nil {
			break
		}
		if attempt >= 3 || !errors.Is(err, syscall.EADDRINUSE) {
			t.Fatal(err)
		}
		t.Logf("setup bind on 127.0.0.1:%d failed (%v), allocating another port", f.node.ServerPort, err)
		f.box.Stop()
		f.node.ServerPort = freeTestPort(t)
		f.box = New(config.KernelConfig{ConfigDir: f.dir, CustomConfig: filepath.Join(f.dir, "custom.json"), LogLevel: "error"})
	}
	return f
}
func (f *warmFixture) config(edit string, extraSet M, dns M) {
	f.t.Helper()
	sets := []M{f.primary}
	if extraSet != nil {
		sets = append(sets, extraSet)
	}
	rules := []M{{"rule_set": "primary", "action": "reject"}}
	if edit != "" {
		rules = append(rules, M{"domain": edit, "action": "reject"})
	}
	cfg := M{"experimental": M{"cache_file": M{"enabled": false}}, "route": M{"rule_set": sets, "rules": rules}}
	if dns != nil {
		cfg["dns"] = dns
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		f.t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(f.dir, "custom.json"), b, 0600); err != nil {
		f.t.Fatal(err)
	}
}
func (f *warmFixture) request() warmRequest {
	f.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case r := <-f.requests:
			if r.ctx.Err() == nil {
				return r
			}
		case <-deadline:
			f.t.Fatal("expected HTTP request")
		}
	}
}
func (f *warmFixture) confirm(body, etag, domain string) {
	f.t.Helper()
	r := f.request()
	r.reply <- warmReply{200, etag, body}
	f.waitFor(domain)
	// Joining the worker establishes that this refresh predates the next edit.
	updater := f.box.box.Router().(*nativeRoute.Router).CurrentRuleSetUpdater()
	updater.Pause()
	updater.Start()
}
func (f *warmFixture) matches(domain string) bool {
	set, ok := f.box.box.Router().RuleSet("primary")
	return ok && set.Match(&adapter.InboundContext{Domain: domain})
}
func (f *warmFixture) waitFor(domain string) {
	f.t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for !f.matches(domain) {
		if time.Now().After(deadline) {
			f.t.Fatalf("did not match %s", domain)
		}
		time.Sleep(time.Millisecond)
	}
}
func (f *warmFixture) check(edit, want, absent string) {
	f.t.Helper()
	if !f.matches(want) || f.matches(absent) {
		f.t.Fatalf("wanted %s only; got wanted=%v unwanted=%v", want, f.matches(want), f.matches(absent))
	}
	for _, r := range f.box.box.Router().Rules() {
		if strings.Contains(r.String(), edit) && r.Match(&adapter.InboundContext{Domain: edit}) {
			return
		}
	}
	f.t.Fatalf("new local rule %s was not active", edit)
}
func (f *warmFixture) reload(n *model.NodeSpec) error {
	return f.box.Reload(n, testUsers, kernel.TLSCert{})
}

func TestWarmRuleHandoff(t *testing.T) {
	for _, etag := range []string{"", "v1"} {
		t.Run("etag="+etag, func(t *testing.T) {
			f := newWarmFixture(t)
			f.confirm(warmBody("updated.example"), etag, "updated.example")
			slow := f.request()
			if slow.condition != etag {
				t.Fatalf("conditional request %q", slow.condition)
			}
			original := f.box.box
			f.config("first-edit.example", nil, nil)
			if err := f.reload(f.node); err != nil {
				t.Fatal(err)
			}
			f.check("first-edit.example", "updated.example", "initial.example")
			// No later HTTP 200 was allowed. Make the current source explicitly fail.
			r := f.request()
			if r.condition != etag {
				t.Fatalf("wrong ETag after reload: %q", r.condition)
			}
			r.reply <- warmReply{status: 503}
			next := f.request()
			next.reply <- warmReply{status: 503}
			f.config("second-edit.example", nil, nil)
			if err := f.reload(f.node); err != nil {
				t.Fatal(err)
			}
			f.check("second-edit.example", "updated.example", "initial.example")
			if f.box.box != original || f.successes.Load() != 1 {
				t.Fatal("unexpected restart or additional download")
			}
		})
	}
	t.Run("conditional-refresh", func(t *testing.T) {
		f := newWarmFixture(t)
		f.confirm(warmBody("updated.example"), "v1", "updated.example")
		first := f.request()
		if first.condition != "v1" {
			t.Fatalf("conditional ETag: %s", first.condition)
		}
		first.reply <- warmReply{status: 304}
		// The next request means the old updater has processed the 304.
		pending := f.request()
		if pending.condition != "v1" {
			t.Fatal("304 lost the ETag")
		}
		f.config("after-304.example", nil, nil)
		if err := f.reload(f.node); err != nil {
			t.Fatal(err)
		}
		f.check("after-304.example", "updated.example", "initial.example")
		if next := f.request(); next.condition != "v1" || f.successes.Load() != 1 {
			t.Fatal("304 handoff lost the ETag or redownloaded the body")
		}
	})
	t.Run("refresh-during-preflight", func(t *testing.T) {
		f := newWarmFixture(t)
		f.confirm(warmBody("updated.example"), "v1", "updated.example")
		active := f.request()
		f.config("edit.example", M{"type": "remote", "format": "source", "tag": "gate", "url": f.mirror.URL + "/gate"}, nil)
		done := make(chan error, 1)
		go func() { done <- f.reload(f.node) }()
		gate := f.request()
		if gate.path != "/gate" {
			t.Fatalf("unexpected preflight request %s", gate.path)
		}
		active.reply <- warmReply{200, "v2", warmBody("newest.example")}
		f.waitFor("newest.example")
		gate.reply <- warmReply{200, "gate", warmBody("gate.example")}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		f.check("edit.example", "newest.example", "updated.example")
	})
	t.Run("changed-source-and-cold-start", func(t *testing.T) {
		f := newWarmFixture(t)
		f.confirm(warmBody("updated.example"), "v1", "updated.example")
		f.primary["url"] = f.mirror.URL + "/new"
		f.config("changed.example", nil, nil)
		if err := f.reload(f.node); err != nil {
			t.Fatal(err)
		}
		f.check("changed.example", "initial.example", "updated.example")
		r := f.request()
		if r.path != "/new" || r.condition != "" {
			t.Fatal("inherited old source")
		}
		r.reply <- warmReply{200, "new", warmBody("new-source.example")}
		f.waitFor("new-source.example")
		f.box.Stop()
		if err := f.box.Start(f.node, testUsers, kernel.TLSCert{}); err != nil {
			t.Fatal(err)
		}
		f.check("changed.example", "initial.example", "new-source.example")
	})
	t.Run("changed-format", func(t *testing.T) {
		f := newWarmFixture(t)
		f.confirm(warmBody("updated.example"), "v1", "updated.example")
		var rs option.PlainRuleSetCompat
		if err := json.Unmarshal([]byte(warmBody("binary.example")), &rs); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if err := srs.Write(&buf, rs.Options, rs.Version); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.primary["initial_path"].(string), buf.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		f.primary["format"] = "binary"
		f.config("binary-edit.example", nil, nil)
		if err := f.reload(f.node); err != nil {
			t.Fatal(err)
		}
		f.check("binary-edit.example", "binary.example", "updated.example")
	})
	t.Run("rejected-dns-keeps-listener-and-updater", func(t *testing.T) {
		f := newWarmFixture(t)
		f.confirm(warmBody("updated.example"), "v1", "updated.example")
		dns := M{"servers": []M{{"tag": "resolver", "type": "udp", "server": "127.0.0.1"}}, "rules": []M{{"rule_set": "guard", "query_type": "A", "action": "route", "server": "resolver"}}}
		guard := M{"type": "inline", "tag": "guard", "rules": []M{{"domain": "allowed.example"}}}
		f.config("valid.example", guard, dns)
		if err := f.reload(f.node); err != nil {
			t.Fatal(err)
		}
		before := f.box.box
		guard["rules"] = []M{{"ip_cidr": "192.0.2.1/32"}}
		f.config("invalid.example", guard, dns)
		n := *f.node
		n.ServerPort = freeTestPort(t)
		err := f.reload(&n)
		if !errors.Is(err, kernel.ErrResourcePreparation) || !strings.Contains(err.Error(), "validate refreshed rules") || f.box.box != before {
			t.Fatalf("expected pre-stop DNS rejection, got %v", err)
		}
		f.check("valid.example", "updated.example", "initial.example")
		r := f.request()
		if r.condition != "v1" {
			t.Fatal("original updater lost ETag")
		}
		r.reply <- warmReply{200, "v2", warmBody("after-rejection.example")}
		f.waitFor("after-rejection.example")
	})
	t.Run("rebuild-and-rollback", func(t *testing.T) {
		f := newWarmFixture(t)
		f.confirm(warmBody("updated.example"), "v1", "updated.example")
		dns := M{"servers": []M{{"type": "udp", "tag": "resolver", "server": "127.0.0.1"}}}
		f.config("full.example", nil, dns)
		previous := f.box.box
		if err := f.reload(f.node); err != nil {
			t.Fatal(err)
		}
		if previous == f.box.box {
			t.Fatal("expected full reconstruction")
		}
		f.check("full.example", "updated.example", "initial.example")
		occupied, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer occupied.Close()
		n := *f.node
		n.ServerPort = occupied.Addr().(*net.TCPAddr).Port
		// Candidate deliberately selects a different source. Recovery needs the original one.
		f.primary["url"] = f.mirror.URL + "/unpublished"
		f.config("unpublished.example", nil, dns)
		var restored *kernel.RestoredError
		if err = f.reload(&n); !errors.As(err, &restored) {
			t.Fatalf("expected restored instance: %v", err)
		}
		f.check("full.example", "updated.example", "initial.example")
	})
}

func TestLocalRuleSetWatcherAfterHandoff(t *testing.T) {
	f := newWarmFixture(t)
	f.confirm(warmBody("remote.example"), "v1", "remote.example")
	path := filepath.Join(f.dir, "local.json")
	write := func(domain string) {
		t.Helper()
		tmp := path + ".new"
		if err := os.WriteFile(tmp, []byte(warmBody(domain)), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, path); err != nil {
			t.Fatal(err)
		}
	}
	write("first.example")
	f.primary = M{"type": "local", "format": "source", "tag": "primary", "path": path}
	f.config("local.example", nil, nil)
	if err := f.reload(f.node); err != nil {
		t.Fatal(err)
	}
	f.check("local.example", "first.example", "remote.example")

	// A local-only generation must not start a remote timer with an empty queue.
	u := f.box.box.Router().(*nativeRoute.Router).CurrentRuleSetUpdater()
	if u == nil {
		t.Fatal("missing local rule-set updater")
	}
	u.Pause()
	u.Start()
	write("second.example")
	f.waitFor("second.example")
	f.check("local.example", "second.example", "first.example")

	f.config("edited.example", nil, nil)
	if err := f.reload(f.node); err != nil {
		t.Fatal(err)
	}
	write("third.example")
	f.waitFor("third.example")
	f.check("edited.example", "third.example", "second.example")
}
