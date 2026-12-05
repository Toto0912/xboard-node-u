package xray

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/cedar2025/xboard-node/internal/panel"
	xnet "github.com/xtls/xray-core/common/net"
	core "github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/infra/conf/serial"
)

func TestCredentialRotationTransportContinuity(t *testing.T) {
	cert := fallbackCertificate(t)
	pair, err := tls.X509KeyPair(cert.CertPEM, cert.KeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	target := httptest.NewUnstartedServer(nil)
	target.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS13, NextProtos: []string{"h2", "http/1.1"}, CurvePreferences: []tls.CurveID{tls.X25519}}
	target.StartTLS()
	defer target.Close()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	echo, stop := startLocalTCPEcho(t)
	defer stop()
	dest, err := xnet.ParseDestination(fmt.Sprintf("tcp:127.0.0.1:%d", echo))
	if err != nil {
		t.Fatal(err)
	}
	for _, transport := range []string{"tcp", "ws", "httpupgrade", "reality"} {
		t.Run(transport, func(t *testing.T) {
			kcfg := config.KernelConfig{Type: "xray", ConfigDir: t.TempDir(), LogLevel: "error", CustomOutbound: []M{{"tag": "direct", "protocol": "freedom", "settings": M{"finalRules": []M{{"action": "allow", "ip": []string{"127.0.0.1/32"}}}}}}}
			port := freeTestPort(t)
			pc := &panel.NodeConfig{Protocol: "vless", ListenIP: "127.0.0.1", ServerPort: port, Network: transport, TLS: 1, TLSSettings: M{"server_name": "localhost"}}
			stream := M{"network": transport, "security": "tls", "tlsSettings": M{"serverName": "localhost", "alpn": []string{"http/1.1"}, "pinnedPeerCertSha256": certPin(cert)}}
			if transport == "reality" {
				pc.Network = "tcp"
				pc.TLS = 2
				pc.TLSSettings = M{"server_name": "localhost", "private_key": base64.RawURLEncoding.EncodeToString(key.Bytes()), "short_id": "0123456789abcdef", "dest": strings.TrimPrefix(target.URL, "https://")}
				stream = M{"network": "tcp", "security": "reality", "realitySettings": M{"serverName": "localhost", "fingerprint": "chrome", "password": base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()), "shortId": "0123456789abcdef", "spiderX": "/"}}
			}
			n, err := model.NodeSpecFromPanelValidated(pc, kcfg)
			if err != nil {
				t.Fatal(err)
			}
			n.CustomRoutes = []M{{"type": "field", "ip": []string{"127.0.0.1/32"}, "outboundTag": "direct"}}
			x := New(kcfg)
			users := []model.UserSpec{{ID: 1, UUID: "11111111-1111-4111-8111-111111111111"}, {ID: 2, UUID: "22222222-2222-4222-8222-222222222222"}}
			if err := x.Start(n, users, cert); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(x.Stop)
			original := x.instance
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			t.Cleanup(cancel)
			dial := func(uuid string) net.Conn {
				settings := M{"vnext": []M{{"address": "127.0.0.1", "port": port, "users": []M{{"id": uuid, "encryption": "none"}}}}}
				raw, _ := json.Marshal(M{"log": M{"loglevel": "error"}, "outbounds": []M{{"protocol": "vless", "settings": settings, "streamSettings": stream}}})
				pb, err := serial.LoadJSONConfig(bytes.NewReader(raw))
				if err != nil {
					t.Fatal(err)
				}
				client, err := core.New(pb)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { client.Close() })
				if err := client.Start(); err != nil {
					t.Fatal(err)
				}
				conn, err := core.Dial(ctx, client, dest)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { conn.Close() })
				return conn
			}
			exchange := func(conn net.Conn) {
				if _, err := conn.Write([]byte("ping")); err != nil {
					t.Fatal(err)
				}
				var buf [4]byte
				if _, err := io.ReadFull(conn, buf[:]); err != nil || string(buf[:]) != "ping" {
					t.Fatalf("echo = %q (%v)", buf, err)
				}
			}
			b := dial(users[1].UUID)
			exchange(b)
			for i, mode := range []string{"closed", "simultaneous", "multiple"} {
				t.Log(mode)
				a := dial(users[0].UUID)
				exchange(a)
				other := dial(users[0].UUID)
				exchange(other)
				closed := make(chan struct{})
				switch mode {
				case "closed":
					a.Close()
					other.Close()
					close(closed)
				case "simultaneous":
					go func() { a.Close(); close(closed) }()
				default:
					close(closed)
				}
				users = append([]model.UserSpec(nil), users...)
				users[0].UUID = fmt.Sprintf("33333333-3333-4333-8333-%012d", i+1)
				if _, _, err := x.UpdateUsers(users); err != nil {
					t.Fatal(err)
				}
				<-closed
				if x.instance != original {
					t.Fatal("listener replaced")
				}
				exchange(b)
				exchange(dial(users[0].UUID))
				if mode != "closed" {
					done := make(chan error, 1)
					go func() { var p [1]byte; _, err := other.Read(p[:]); done <- err }()
					select {
					case err := <-done:
						if err == nil {
							t.Fatal("retired connection remained open")
						}
					case <-time.After(3 * time.Second):
						t.Fatal("retirement did not close old stream")
					}
				}
			}
		})
	}
}
