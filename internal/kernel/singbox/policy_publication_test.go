package singbox

import (
	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/miekg/dns"
	"github.com/sagernet/sing-box/adapter"
	Mdata "github.com/sagernet/sing/common/metadata"
	"github.com/sagernet/sing/service"
	"net"
	"sync"
	"testing"
	"time"
)

func TestAuditPolicyPublicationWait(t *testing.T) {
	socket, e := net.ListenPacket("udp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	seen, release := make(chan struct{}), make(chan struct{})
	var once, free sync.Once
	releaseAll := func() { free.Do(func() { close(release) }) }
	ready := make(chan struct{})
	dnsSrv := &dns.Server{PacketConn: socket, NotifyStartedFunc: func() { close(ready) }, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, m *dns.Msg) {
		once.Do(func() { close(seen) })
		<-release
		r := new(dns.Msg)
		r.SetReply(m)
		if m.Question[0].Qtype == dns.TypeA {
			r.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: m.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 1}, A: net.IPv4(192, 0, 2, 1)}}
		}
		_ = w.WriteMsg(r)
	})}
	go dnsSrv.ActivateAndServe()
	<-ready
	defer dnsSrv.Shutdown()
	n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t), Routes: []model.RouteRule{{Match: []string{"slow.example"}, Action: "resolve", ActionValue: socket.LocalAddr().String()}}}
	sb := New(config.KernelConfig{ConfigDir: t.TempDir(), LogLevel: "error"})
	if e := sb.Start(n, testUsers, kernel.TLSCert{}); e != nil {
		t.Fatal(e)
	}
	defer sb.Stop()
	defer releaseAll()
	router := service.FromContext[adapter.Router](sb.ctx)
	match := func(name string) {
		router.PreMatch(adapter.InboundContext{Network: "tcp", Destination: Mdata.Socksaddr{Fqdn: name, Port: 443}}, nil)
	}
	done1 := make(chan struct{})
	go func() { match("slow.example"); close(done1) }()
	select {
	case <-seen:
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("DNS not reached")
	}
	nc := *n
	nc.Routes = append(append([]model.RouteRule(nil), n.Routes...), model.RouteRule{Match: []string{"different.example"}, Action: "block"})
	published := make(chan error, 1)
	go func() { published <- sb.Reload(&nc, testUsers, kernel.TLSCert{}) }()
	select {
	case err := <-published:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("publication waited for slow DNS")
	}
	done2 := make(chan struct{})
	go func() { match("independent.example"); close(done2) }()
	select {
	case <-done2:
	case <-time.After(time.Second):
		t.Fatal("independent match waited for slow DNS")
	}
	releaseAll()
	<-done1
}
