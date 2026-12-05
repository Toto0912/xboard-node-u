package xray

import (
	"context"
	"errors"
	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
	gorillaws "github.com/gorilla/websocket"
	corews "github.com/xtls/xray-core/transport/internet/websocket"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func auditNode(t *testing.T, proto string) (*Xray, *model.NodeSpec, []model.UserSpec) {
	t.Helper()
	n := &model.NodeSpec{Protocol: proto, Network: "tcp", ListenIP: "127.0.0.1", ServerPort: reserveFreeTCPPort(t)}
	a := []model.UserSpec{{ID: 12, UUID: "11111111-1111-4111-8111-111111111111"}}
	x := New(config.KernelConfig{Type: "xray", LogLevel: "error", ConfigDir: t.TempDir()})
	if err := x.Start(n, a, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(x.Stop)
	return x, n, a
}
func TestAuditOrdinaryWSClose(t *testing.T) {
	x, n, us := auditNode(t, "vless")
	cch := make(chan *gorillaws.Conn, 1)
	up := gorillaws.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, e := up.Upgrade(w, r, nil)
		if e == nil {
			cch <- c
		}
	}))
	defer srv.Close()
	peer, _, e := gorillaws.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if e != nil {
		t.Fatal(e)
	}
	defer peer.Close()
	c := <-cch
	handle := corews.NewConnection(c, c.RemoteAddr(), nil, 0)
	ac, e := toMemoryUser("vless", n, us[0])
	if e != nil || !x.limitDispatcher.registerManagedSession(context.Background(), ac, handle) {
		t.Fatal("register")
	}
	e = c.UnderlyingConn().Close()
	if e != nil {
		t.Fatal(e)
	}
	e = x.retireAccounts(us)
	t.Logf("already-closed WebSocket; hasError=%v isNetClosed=%v kernelRunning=%v", e != nil, errors.Is(e, net.ErrClosed), x.IsRunning())
	if e != nil || !x.IsRunning() {
		t.Fatal("healthy instance stopped", e)
	}
}
func TestAuditXrayInterface(t *testing.T) {
	x, n, us := auditNode(t, "vless")
	_, _, e := x.UpdateUsers(nil)
	t.Logf("empty roster returned=%v running=%v", e, x.IsRunning())
	if e != nil || x.IsRunning() {
		t.Fatal("empty list must stop listener")
	}
	x.Stop()
	e = x.Reload(n, nil, kernel.TLSCert{})
	t.Logf("same empty snapshot after stop returned=%v running=%v", e, x.IsRunning())
	if e != nil || x.IsRunning() {
		t.Fatal("stopped fast path differs")
	}
	if e = x.Reload(n, us, kernel.TLSCert{}); e != nil || !x.IsRunning() {
		t.Fatal("nonempty reload must restart", e)
	}
}
func TestAuditStartupRecovery(t *testing.T) {
	x, n, us := auditNode(t, "vless")
	ln, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer ln.Close()
	bad := *n
	bad.ServerPort = ln.Addr().(*net.TCPAddr).Port
	e = x.Reload(&bad, us, kernel.TLSCert{})
	var restored *kernel.RestoredError
	t.Logf("busy port: failed=%v original running=%v typed restoration=%v", e != nil, x.IsRunning(), errors.As(e, &restored))
	if e == nil || !x.IsRunning() || restored == nil || len(restored.Users) != len(us) {
		t.Fatal("rollback differs")
	}
}
func TestAuditRosterCoverageAndErrors(t *testing.T) {
	for _, proto := range []string{"vless", "vmess", "trojan"} {
		t.Run(proto, func(t *testing.T) {
			x, _, _ := auditNode(t, proto)
			tracked := x.limitDispatcher.accounts != nil
			t.Logf("native account generations installed=%v", tracked)
			if !tracked {
				t.Fatal("different gates")
			}
		})
	}
	x := New(config.KernelConfig{Type: "xray", LogLevel: "error", ConfigDir: t.TempDir()})
	defer x.Stop()
	const marker = "synthetic-invalid-uuid-only-for-audit-0000000000"
	for _, proto := range []string{"vless", "vmess"} {
		n := &model.NodeSpec{Protocol: proto, Network: "tcp", ServerPort: reserveFreeTCPPort(t), ListenIP: "127.0.0.1"}
		e := x.Start(n, []model.UserSpec{{ID: 12, UUID: marker}}, kernel.TLSCert{})
		if e == nil {
			t.Fatal("accepted invalid syntax")
		}
		if strings.Contains(e.Error(), marker) {
			t.Fatal("error exposed credential")
		}
	}
	a, e := toMemoryUser("shadowsocks", &model.NodeSpec{Protocol: "shadowsocks", Cipher: "aes-128-gcm"}, model.UserSpec{ID: 1})
	if e == nil || a != nil {
		t.Fatal("empty credential accepted")
	}
}
