package singbox

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/service"
	"golang.org/x/net/proxy"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
)

func TestPanelDNSResolvesBeforeRouting(t *testing.T) {
	var mu sync.Mutex
	queries := map[string]int{}
	resolver := func(network, bind, target, label string) string {
		socket, err := net.ListenPacket(network, bind)
		if err != nil {
			t.Fatal(err)
		}
		ready := make(chan struct{})
		srv := &dns.Server{PacketConn: socket, NotifyStartedFunc: func() { close(ready) }, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
			name := q.Question[0].Name
			mu.Lock()
			queries[label+name]++
			mu.Unlock()
			r := new(dns.Msg)
			r.SetReply(q)
			switch name {
			case "stall.example.":
				return
			case "missing.example.":
				r.Rcode = dns.RcodeNameError
			default:
				ip := target
				if name == "private.example." {
					ip = "127.0.0.4"
				}
				if q.Question[0].Qtype == dns.TypeA {
					r.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 10}, A: net.ParseIP(ip)}}
				}
			}
			w.WriteMsg(r)
		})}
		go srv.ActivateAndServe()
		<-ready
		t.Cleanup(func() { srv.Shutdown() })
		return socket.LocalAddr().String()
	}
	a := resolver("udp4", "127.0.0.1:0", "127.0.0.2", "A")
	b := resolver("udp6", "[::1]:0", "127.0.0.3", "B")
	var port int
	for _, ip := range []string{"127.0.0.2", "127.0.0.3", "127.0.0.4"} {
		listener, err := net.Listen("tcp4", net.JoinHostPort(ip, strconv.Itoa(port)))
		if err != nil {
			t.Fatal(err)
		}
		port = listener.Addr().(*net.TCPAddr).Port
		t.Cleanup(func() { listener.Close() })
		go func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				go func() {
					defer conn.Close()
					var ping [1]byte
					if _, e := io.ReadFull(conn, ping[:]); e == nil {
						io.WriteString(conn, ip)
					}
				}()
			}
		}()
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "custom.json")
	host, p, _ := net.SplitHostPort(a)
	ap, _ := strconv.Atoi(p)
	local := M{"dns": M{"servers": []M{{"type": "udp", "tag": "default", "server": host, "server_port": ap}}}, "route": M{"default_domain_resolver": "default", "rules": []M{{"ip_cidr": []string{"127.0.0.2/32", "127.0.0.3/32"}, "outbound": "direct"}}}}
	_, portB, _ := net.SplitHostPort(b)
	dnsPort, _ := strconv.Atoi(portB)
	dnsConfig := local["dns"].(M)
	dnsConfig["servers"] = append(dnsConfig["servers"].([]M), M{"type": "udp", "tag": "customB", "server": "::1", "server_port": dnsPort})
	dnsConfig["rules"] = []M{{"rule_set": "shared", "action": "route", "server": "customB"}}
	shared := M{"type": "inline", "tag": "shared", "rules": []M{{"domain": []string{"one.shared"}}}}
	local["route"].(M)["rule_set"] = []M{shared, {"type": "inline", "tag": "geosite-routed", "rules": []M{{"domain": []string{"selected.example"}}}}}
	data, _ := json.Marshal(local)
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t), Routes: []model.RouteRule{
		{Match: []string{"geosite:routed", "private.example", "missing.example", "stall.example"}, Action: "resolve", ActionValue: b},
		{Match: []string{"selected.example"}, Action: "resolve", ActionValue: a}}}
	sb := New(config.KernelConfig{ConfigDir: dir, CustomConfig: file, LogLevel: "error"})
	if err := sb.Start(n, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	defer sb.Stop()
	d, err := proxy.SOCKS5("tcp", net.JoinHostPort(n.ListenIP, strconv.Itoa(n.ServerPort)), &proxy.Auth{User: testUsers[0].UUID, Password: testUsers[0].UUID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	probe := func(name string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		conn, err := d.(proxy.ContextDialer).DialContext(ctx, "tcp", net.JoinHostPort(name, strconv.Itoa(port)))
		if err != nil {
			return "", err
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err = conn.Write([]byte("x")); err != nil {
			return "", err
		}
		bytes, err := io.ReadAll(conn)
		if len(bytes) == 0 && err == nil {
			err = fmt.Errorf("connection closed")
		}
		return string(bytes), err
	}
	for _, pair := range [][2]string{{"selected.example", "127.0.0.3"}, {"other.example", "127.0.0.2"}, {"127.0.0.3", "127.0.0.3"}, {"missing.example", ""}, {"private.example", ""}, {"stall.example", ""}, {"after.example", "127.0.0.2"}} {
		now := time.Now()
		got, err := probe(pair[0])
		if pair[1] != got || (pair[1] == "") != (err != nil) || time.Since(now) > 5*time.Second {
			t.Fatalf("%s got %q err=%v elapsed=%s", pair[0], got, err, time.Since(now))
		}
	}
	original := sb.box
	dnsRouter := service.FromContext[adapter.DNSRouter](sb.ctx)
	lookup := func(domain, want string) {
		ips, e := dnsRouter.Lookup(context.Background(), domain, adapter.DNSQueryOptions{DisableCache: true})
		if e != nil || len(ips) != 1 || ips[0].String() != want {
			t.Fatalf("shared %s: %v %v", domain, ips, e)
		}
	}
	lookup("one.shared", "127.0.0.3")
	lookup("two.shared", "127.0.0.2")
	shared["rules"] = []M{{"domain": []string{"two.shared"}}}
	data, _ = json.Marshal(local)
	if err = os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	var inFlight sync.WaitGroup
	started := make(chan struct{}, 4)
	for range 4 {
		inFlight.Add(1)
		go func() {
			defer inFlight.Done()
			started <- struct{}{}
			for range 6 {
				answers, e := dnsRouter.Lookup(context.Background(), "one.shared", adapter.DNSQueryOptions{DisableCache: true})
				if e != nil || len(answers) != 1 || (answers[0].String() != "127.0.0.2" && answers[0].String() != "127.0.0.3") {
					t.Errorf("incomplete DNS rules during swap: %v %v", answers, e)
					return
				}
			}
		}()
	}
	for range 4 {
		<-started
	}
	defer inFlight.Wait()
	if err = sb.Reload(n, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	if sb.box != original {
		t.Fatal("shared DNS references restarted the box")
	}
	lookup("two.shared", "127.0.0.3")
	lookup("one.shared", "127.0.0.2")
	inFlight.Wait()
	// All DNS replies observed by these probes already passed the counter lock.
	mu.Lock()
	observed := maps.Clone(queries)
	mu.Unlock()
	if observed["Bselected.example."] == 0 || observed["Aselected.example."] != 0 || observed["Aother.example."] == 0 || observed["Bprivate.example."] == 0 {
		t.Fatal(observed)
	}
	for name := range observed {
		if strings.Contains(name, "127.0.0.3") {
			t.Fatal(observed)
		}
	}
	reordered := *n
	reordered.Routes = []model.RouteRule{n.Routes[1], n.Routes[0]}
	if err := sb.Reload(&reordered, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	if sb.box != original {
		t.Fatal("resolver priority restarted the box")
	}
	for _, name := range []string{"selected.example", "other.example"} {
		if got, err := probe(name); err != nil || got != "127.0.0.2" {
			t.Fatalf("%s after reorder: %s %v", name, got, err)
		}
	}
	// A new endpoint changes the transport definitions and requires a rebuild.
	reordered.Routes[0].ActionValue = resolver("udp4", "127.0.0.1:0", "127.0.0.3", "C")
	if err := sb.Reload(&reordered, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	if got, err := probe("selected.example"); sb.box == original || err != nil || got != "127.0.0.3" {
		t.Fatalf("new DNS transport: %s %v", got, err)
	}
}

func TestPanelDNSPreservesImplicitResolver(t *testing.T) {
	n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t), Routes: []model.RouteRule{{Match: []string{"example.com"}, Action: "resolve", ActionValue: "1.1.1.1"}, {Match: []string{"example.net"}, Action: "resolve", ActionValue: "1.1.1.1:53"}}}
	cfg := buildConfig(config.KernelConfig{}, n, testUsers, kernel.TLSCert{})
	servers := cfg["dns"].(M)["servers"].([]M)
	if len(servers) != 2 || servers[0]["type"] != "local" || cfg["route"].(M)["default_domain_resolver"] != servers[0]["tag"] {
		t.Fatal(cfg["dns"])
	}
	tag := servers[1]["tag"].(string)
	custom := M{"dns": M{"servers": []M{{"type": "local", "tag": tag}}}}
	cfg = buildWithCustom(config.KernelConfig{}, n, testUsers, kernel.TLSCert{}, custom)
	servers = cfg["dns"].(M)["servers"].([]M)
	if len(servers) != 2 || servers[1]["tag"] == tag || cfg["route"].(M)["default_domain_resolver"] != tag {
		t.Fatalf("tag collision or changed default: %v", cfg["dns"])
	}
}

// Hold the first upstream response across publication. Its subsequent
// response match must still see the original IP rule set.
func TestDNSExchangeAcrossRuleRetirement(t *testing.T) {
	for _, async := range []bool{false, true} {
		for _, cancelQuery := range []bool{false, true} {
			t.Run(fmt.Sprintf("async=%t/cancel=%t", async, cancelQuery), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
				defer cancel()
				entered, release := make(chan struct{}), make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				var oldCalls, fallbackOld, fallbackNew atomic.Int32
				server := func(tag, ip string) M {
					socket, err := net.ListenPacket("udp4", "127.0.0.1:0")
					if err != nil {
						t.Fatal(err)
					}
					ready := make(chan struct{})
					srv := &dns.Server{PacketConn: socket, NotifyStartedFunc: func() { close(ready) }, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
						old := q.Question[0].Name == "held.test."
						if tag == "gate" && old && oldCalls.Add(1) == 1 {
							close(entered)
							select {
							case <-release:
							case <-ctx.Done():
								return
							}
						}
						if tag == "fallback" {
							if old {
								fallbackOld.Add(1)
							} else {
								fallbackNew.Add(1)
							}
						}
						r := new(dns.Msg)
						r.SetReply(q)
						r.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 1}, A: net.ParseIP(ip)}}
						w.WriteMsg(r)
					})}
					go srv.ActivateAndServe()
					<-ready
					t.Cleanup(func() { unblock(); srv.Shutdown() })
					return M{"type": "udp", "tag": tag, "server": "127.0.0.1", "server_port": socket.LocalAddr().(*net.UDPAddr).Port}
				}
				dir := t.TempDir()
				file := filepath.Join(dir, "custom.json")
				set := M{"type": "inline", "tag": "shared", "rules": []M{{"ip_cidr": []string{"192.0.2.1/32"}}}}
				conf := M{"dns": M{"servers": []M{server("gate", "192.0.2.1"), server("fallback", "192.0.2.2")}, "rules": []M{
					{"action": "evaluate", "server": "gate"},
					{"match_response": true, "rule_set": "shared", "action": "respond"},
					{"action": "route", "server": "fallback"},
				}}, "route": M{"rule_set": []M{set}, "default_domain_resolver": "gate"}}
				write := func() {
					b, e := json.Marshal(conf)
					if e != nil {
						t.Fatal(e)
					}
					if e = os.WriteFile(file, b, 0600); e != nil {
						t.Fatal(e)
					}
				}
				write()
				n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t)}
				sb := New(config.KernelConfig{ConfigDir: dir, CustomConfig: file, LogLevel: "error"})
				if e := sb.Start(n, testUsers, kernel.TLSCert{}); e != nil {
					t.Fatal(e)
				}
				defer sb.Stop()
				r := service.FromContext[adapter.DNSRouter](sb.ctx)
				opts := adapter.DNSQueryOptions{DisableCache: true}
				query := func(name string) *dns.Msg { return new(dns.Msg).SetQuestion(name, dns.TypeA) }
				address := func(m *dns.Msg) string {
					if m != nil && len(m.Answer) == 1 {
						if a, ok := m.Answer[0].(*dns.A); ok {
							return a.A.String()
						}
					}
					return ""
				}
				type result struct {
					msg *dns.Msg
					err error
				}
				answer := make(chan result, 2)
				var calls atomic.Int32
				held, finish := context.WithCancel(ctx)
				defer finish()
				callback := func(m *dns.Msg, e error) { calls.Add(1); answer <- result{m, e} }
				go func() {
					if async {
						r.ExchangeAsync(held, query("held.test."), opts, callback)
					} else {
						callback(r.Exchange(held, query("held.test."), opts))
					}
				}()
				defer unblock()
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal("held exchange did not reach gate")
				}
				set["rules"] = []M{{"ip_cidr": []string{"192.0.2.9/32"}}}
				write()
				swapped := make(chan error, 1)
				go func() { swapped <- sb.Reload(n, testUsers, kernel.TLSCert{}) }()
				for {
					m, e := r.Exchange(ctx, query("fresh.test."), opts)
					if e != nil {
						t.Fatal(e)
					}
					if address(m) == "192.0.2.2" {
						break
					}
					select {
					case <-ctx.Done():
						t.Fatal("new generation did not publish")
					case <-time.After(time.Millisecond):
					}
				}
				select {
				case e := <-swapped:
					t.Fatalf("retired held exchange prematurely: %v", e)
				default:
				}
				if cancelQuery {
					finish()
				} else {
					unblock()
				}
				select {
				case out := <-answer:
					if cancelQuery && out.err == nil || !cancelQuery && (out.err != nil || address(out.msg) != "192.0.2.1") {
						t.Fatalf("held result: %v %v", out.msg, out.err)
					}
				case <-ctx.Done():
					t.Fatal("held exchange did not finish")
				}
				unblock()
				select {
				case e := <-swapped:
					if e != nil {
						t.Fatal(e)
					}
				case <-ctx.Done():
					t.Fatal("generation not released")
				}
				if calls.Load() != 1 || oldCalls.Load() != 1 || fallbackOld.Load() != 0 || fallbackNew.Load() == 0 {
					t.Fatalf("callbacks=%d gate=%d fallback old=%d new=%d", calls.Load(), oldCalls.Load(), fallbackOld.Load(), fallbackNew.Load())
				}
			})
		}
	}
}
