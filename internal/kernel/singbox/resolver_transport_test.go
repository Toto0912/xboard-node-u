package singbox

import (
	"encoding/json"
	"fmt"
	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/download"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/miekg/dns"
	"github.com/sagernet/sing-box/adapter"
	D "github.com/sagernet/sing/common/metadata"
	"github.com/sagernet/sing/service"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

func TestAuditSharedReferenceCleanup(t *testing.T) {
	sb := New(config.KernelConfig{LogLevel: "error", ConfigDir: t.TempDir()})
	n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t)}
	if e := sb.Start(n, testUsers, kernel.TLSCert{}); e != nil {
		t.Fatal(e)
	}
	defer sb.Stop()
	manager := service.FromContext[adapter.HTTPClientManager](sb.ctx)
	base := manager.DefaultTransport()
	get := func() int64 {
		return reflect.ValueOf(base).Elem().FieldByName("shared").Elem().FieldByName("activeRefs").FieldByName("v").Int()
	}
	const url = "https://127.0.0.1:1"
	base.CloseIdleConnections()
	before := get()
	wrapped := download.Client(200*time.Millisecond, base)
	_, _ = wrapped.Get(url)
	after := get()
	wrapped.CloseIdleConnections()
	left := get()
	base.CloseIdleConnections()
	t.Logf("before roundtrip=%d, after=%d, after wrapped close=%d, after underlying close=%d", before, after, left, get())
	if after != before+1 || left != before || get() != before {
		t.Fatal("ref accounting differs")
	}
}
func TestAuditFailedLazyCache(t *testing.T) {
	mirror := httptest.NewTLSServer(http.NotFoundHandler())
	defer mirror.Close()
	old := sagerNetGeoSiteRuleSetBaseURL
	sagerNetGeoSiteRuleSetBaseURL = mirror.URL + "/"
	defer func() { sagerNetGeoSiteRuleSetBaseURL = old }()
	sb := New(config.KernelConfig{LogLevel: "error", ConfigDir: t.TempDir()})
	n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t)}
	sb.publicClient = func(d time.Duration, _ http.RoundTripper) *http.Client {
		return &http.Client{Timeout: d, Transport: mirror.Client().Transport}
	}
	if e := sb.Start(n, testUsers, kernel.TLSCert{}); e != nil {
		t.Fatal(e)
	}
	defer sb.Stop()
	next := *n
	next.Routes = []model.RouteRule{{Match: []string{"geosite:qa"}, Action: "block"}}
	e := sb.Reload(&next, testUsers, kernel.TLSCert{})
	first := sb.lazyCache
	if e == nil || first == nil {
		t.Fatal("expected retained first cache")
	}
	_ = sb.Reload(&next, testUsers, kernel.TLSCert{})
	same := sb.lazyCache == first
	sb.Stop()
	t.Logf("failed hot preparation: one handle reused=%v released by stop=%v", same, sb.lazyCache == nil)
	if !same || sb.lazyCache != nil {
		t.Fatal("unexpected lifetime")
	}
}
func TestAuditDomainRejectOrdering(t *testing.T) {
	var hits atomic.Int32
	udp, e := net.ListenPacket("udp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	ready := make(chan struct{})
	d := &dns.Server{PacketConn: udp, NotifyStartedFunc: func() { close(ready) }, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, m *dns.Msg) {
		hits.Add(1)
		r := new(dns.Msg)
		r.SetReply(m)
		r.Rcode = dns.RcodeNameError
		_ = w.WriteMsg(r)
	})}
	go d.ActivateAndServe()
	<-ready
	defer d.Shutdown()
	dir := t.TempDir()
	path := filepath.Join(dir, "r.json")
	b, _ := json.Marshal(M{"route": M{"rules": []M{{"domain": "denied.example", "action": "reject"}}}})
	if e := os.WriteFile(path, b, 0600); e != nil {
		t.Fatal(e)
	}
	for _, use := range []bool{false, true} {
		k := New(config.KernelConfig{LogLevel: "error", ConfigDir: dir, CustomConfig: path})
		n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t)}
		if use {
			n.Routes = []model.RouteRule{{Match: []string{"denied.example"}, Action: "resolve", ActionValue: udp.LocalAddr().String()}}
		}
		if e := k.Start(n, testUsers, kernel.TLSCert{}); e != nil {
			t.Fatal(e)
		}
		router := service.FromContext[adapter.Router](k.ctx)
		before := hits.Load()
		res := router.PreMatch(adapter.InboundContext{Network: "tcp", Destination: D.Socksaddr{Fqdn: "denied.example", Port: 443}}, nil)
		after := hits.Load() - before
		k.Stop()
		t.Logf("matching local reject, panel resolver=%v : DNS queries=%d result=%v", use, after, fmt.Sprint(res.Action))
		if after != 0 {
			t.Fatal("query count differs")
		}
	}
}

func TestInlineHTTPTransportReleasedWithRule(t *testing.T) {
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"version":3,"rules":[{"domain":["resource.example"]}]}`)
	}))
	defer mirror.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "local.json")
	write := func(tag string) {
		c := M{"dns": M{"servers": []M{{"type": "local", "tag": "fixture-dns"}}}}
		if tag != "" {
			c["route"] = M{"rule_set": []M{{"type": "remote", "tag": tag, "format": "source", "url": mirror.URL, "http_client": M{"domain_resolver": "fixture-dns"}}}, "rules": []M{{"rule_set": tag, "outbound": "block"}}}
		}
		data, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("")
	s := New(config.KernelConfig{ConfigDir: dir, CustomConfig: path, LogLevel: "error"})
	n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t)}
	if err := s.Start(n, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	manager := service.FromContext[adapter.HTTPClientManager](s.ctx).(interface{ References() ([]string, []string) })
	count := func() int {
		_, dns := manager.References()
		n := 0
		for _, tag := range dns {
			if tag == "fixture-dns" {
				n++
			}
		}
		return n
	}
	baseline := count()
	for i := 0; i < 3; i++ {
		write(fmt.Sprint("set", i))
		if err := s.Reload(n, testUsers, kernel.TLSCert{}); err != nil {
			t.Fatal(err)
		}
		if count() != baseline+1 {
			t.Fatalf("inline transport count %d baseline %d", count(), baseline)
		}
		write("")
		if err := s.Reload(n, testUsers, kernel.TLSCert{}); err != nil {
			t.Fatal(err)
		}
		until := time.Now().Add(time.Second)
		for count() != baseline && time.Now().Before(until) {
			time.Sleep(time.Millisecond)
		}
		if count() != baseline {
			t.Fatal("retired transport still referenced")
		}
	}
}
