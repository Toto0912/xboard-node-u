package xray

import (
	"context"
	"crypto/tls"
	"errors"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/xtls/xray-core/common/protocol"
	xtransport "github.com/xtls/xray-core/transport/internet/tls"
	"net"
	"testing"
	"time"
)

func TestAuditTLSShutdownNotification(t *testing.T) {
	x, n, roster := auditNode(t, "vless")
	crt := upgradeCertificate(t)
	pair, e := tls.X509KeyPair(crt.CertPEM, crt.KeyPEM)
	if e != nil {
		t.Fatal(e)
	}
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	left.SetDeadline(time.Now().Add(2 * time.Second))
	right.SetDeadline(time.Now().Add(2 * time.Second))
	native := tls.Server(left, &tls.Config{Certificates: []tls.Certificate{pair}, SessionTicketsDisabled: true})
	client := tls.Client(right, &tls.Config{InsecureSkipVerify: true})
	handshake := make(chan error, 1)
	go func() { handshake <- native.Handshake() }()
	if e := client.Handshake(); e != nil {
		t.Fatal(e)
	}
	if e := <-handshake; e != nil {
		t.Fatal(e)
	}
	wrapper := &xtransport.Conn{Conn: native}
	a, e := toMemoryUser("vless", n, roster[0])
	if e != nil || !x.limitDispatcher.registerManagedSession(context.Background(), a, wrapper) {
		t.Fatal("register")
	}
	right.Close()
	e = x.retireAccounts([]model.UserSpec{roster[0]})
	t.Logf("TLS shutdown after peer transport close: closeError=%v matches net.ErrClosed=%v running=%v", e != nil, errors.Is(e, net.ErrClosed), x.IsRunning())
	if e != nil || !x.IsRunning() {
		t.Fatal("closing an already disconnected TLS session stopped the listener")
	}
}

type pendingAbort struct {
	net.Conn
	release <-chan struct{}
}

func (c *pendingAbort) Close() error { <-c.release; return net.ErrClosed }
func TestRetirementUsesOneBatchDeadline(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	group := &sessionGroup{conns: make(map[net.Conn]struct{})}
	for i := 0; i < 100; i++ {
		group.conns[&pendingAbort{release: release}] = struct{}{}
	}
	d := &LimitDispatcher{accounts: make(map[string]protocol.Account), managedSessions: map[string]*sessionGroup{userEmail(1): group}}
	now := time.Now()
	err := d.retireAccounts([]model.UserSpec{{ID: 1}})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(now) > 4*time.Second {
		t.Fatalf("retirement deadline: %v elapsed %v", err, time.Since(now))
	}
}
