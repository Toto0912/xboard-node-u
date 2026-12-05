package xray

import (
	"context"
	"encoding/base64"
	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
	"net"
	"sync/atomic"
	"testing"
)

type auditCloseObserver struct {
	net.Conn
	count atomic.Int32
}

func (c *auditCloseObserver) Close() error { c.count.Add(1); return c.Conn.Close() }
func TestAuditCloseNotificationOnRoutineRotation(t *testing.T) {
	for _, name := range []string{"vless", "vmess", "trojan", "traditional-ss", "ss2022", "hysteria2"} {
		t.Run(name, func(t *testing.T) {
			nc := &model.NodeSpec{Protocol: name, ListenIP: "127.0.0.1", Network: "tcp", ServerPort: freeTestPort(t)}
			cert := kernel.TLSCert{}
			switch name {
			case "traditional-ss":
				nc.Protocol = "shadowsocks"
				nc.Cipher = "aes-128-gcm"
			case "ss2022":
				nc.Protocol = "shadowsocks"
				nc.Cipher = "2022-blake3-aes-128-gcm"
				nc.ServerKey = base64.StdEncoding.EncodeToString([]byte("synthetic-key-16"))
			case "hysteria2":
				nc.Protocol = "hysteria"
				nc.Version = 2
				nc.TLS = 1
				cert = upgradeCertificate(t)
			case "trojan":
				nc.TLS = 1
				cert = upgradeCertificate(t)
			}
			x := New(config.KernelConfig{Type: "xray", ConfigDir: t.TempDir(), LogLevel: "error"})
			base := model.UserSpec{ID: 9, UUID: "11111111-1111-4111-8111-111111111111"}
			next := base
			next.UUID = "22222222-2222-4222-8222-222222222222"
			if e := x.Start(nc, []model.UserSpec{base}, cert); e != nil {
				t.Fatal(e)
			}
			defer x.Stop()
			a, e := toMemoryUser(nc.Protocol, nc, base)
			if e != nil {
				t.Fatal(e)
			}
			left, right := net.Pipe()
			defer left.Close()
			defer right.Close()
			handle := &auditCloseObserver{Conn: left}
			if !x.limitDispatcher.registerManagedSession(context.Background(), a, handle) {
				t.Fatal("handle not registered")
			}
			_, _, e = x.UpdateUsers([]model.UserSpec{next})
			if e != nil {
				t.Fatal(e)
			}
			t.Logf("%s: native rotation completed, registered handle close notifications=%d", name, handle.count.Load())
			expected := int32(1)
			if handle.count.Load() != expected {
				t.Fatal("different notification")
			}
		})
	}
}
