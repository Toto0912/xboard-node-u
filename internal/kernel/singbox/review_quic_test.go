//go:build with_quic

package singbox

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/model"
	box "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/include"
	addr "github.com/sagernet/sing/common/metadata"
)

// Verify both directions using different payload sizes across a user update.
func TestReviewQUICDatagrams(t *testing.T) {
	for _, proto := range []string{"hysteria2", "tuic", "tuic-uot"} {
		t.Run(proto, func(t *testing.T) {
			p := proto
			if p == "tuic-uot" {
				p = "tuic"
			}
			sock, err := net.ListenPacket("udp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			serverPort := sock.LocalAddr().(*net.UDPAddr).Port
			sock.Close()
			n := &model.NodeSpec{Protocol: p, ListenIP: "127.0.0.1", ServerPort: serverPort, TLS: 1,
				CustomRoutes: []map[string]any{{"ip_cidr": []string{"127.0.0.1/32"}, "outbound": "direct"}}}
			if p == "hysteria2" {
				n.Protocol = "hysteria"
				n.Version = 2
			}
			s := New(config.KernelConfig{ConfigDir: t.TempDir(), LogLevel: "error"})
			if err := s.Start(n, testUsers[:2], upgradeCertificate(t)); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(s.Stop)
			original := s.box
			target := udpLoopback(t)
			dst := addr.SocksaddrFromNet(target.LocalAddr())
			open := func(user model.UserSpec) net.PacketConn {
				t.Helper()
				out := M{"type": p, "tag": "proxy", "server": "127.0.0.1", "server_port": n.ServerPort, "password": user.UUID, "tls": M{"enabled": true, "insecure": true, "server_name": "localhost", "alpn": []string{"h3"}}}
				if p == "tuic" {
					out["uuid"] = user.UUID
					out["congestion_control"] = "cubic"
					out["udp_over_stream"] = proto == "tuic-uot"
				}
				ctx := include.Context(context.Background())
				opts, err := parseOptions(ctx, M{"log": M{"level": "error"}, "outbounds": []M{out}})
				if err != nil {
					t.Fatal(err)
				}
				client, err := box.New(box.Options{Context: ctx, Options: opts})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = client.Close() })
				if err = client.Start(); err != nil {
					t.Fatal(err)
				}
				outbound, ok := client.Outbound().Outbound("proxy")
				if !ok {
					t.Fatal("no outbound")
				}
				c, err := outbound.ListenPacket(ctx, dst)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { c.Close() })
				return c
			}
			a, b := testUsers[0], testUsers[1]
			want := map[int][2]int64{}
			exchange := func(c net.PacketConn, user int, size int) {
				t.Helper()
				deadline := time.Now().Add(3 * time.Second)
				c.SetDeadline(deadline)
				target.SetDeadline(deadline)
				send := bytes.Repeat([]byte{byte(user + 1)}, size)
				reply := bytes.Repeat([]byte{byte(user + 2)}, size+23)
				if _, err := c.WriteTo(send, target.LocalAddr()); err != nil {
					t.Fatal(err)
				}
				var buffer [4096]byte
				got, peer, err := target.ReadFromUDP(buffer[:])
				if err != nil || !bytes.Equal(buffer[:got], send) {
					t.Fatalf("up size=%d err=%v", got, err)
				}
				if _, err := target.WriteToUDP(reply, peer); err != nil {
					t.Fatal(err)
				}
				got, _, err = c.ReadFrom(buffer[:])
				if err != nil || !bytes.Equal(buffer[:got], reply) {
					t.Fatalf("down size=%d err=%v", got, err)
				}
				prev := want[user]
				want[user] = [2]int64{prev[0] + int64(len(send)), prev[1] + int64(len(reply))}
			}
			first, second := open(a), open(b)
			exchange(first, a.ID, 55)
			exchange(second, b.ID, 85)
			if removed, err := s.RemoveUsers(testUsers[:1]); err != nil || removed != 1 || s.box != original {
				t.Fatalf("update removed=%d err=%v replaced=%v", removed, err, s.box != original)
			}
			exchange(second, b.ID, 131)
			third := open(b)
			for i := 1; i <= 12; i++ {
				exchange(third, b.ID, 35*i)
			}
			limit := time.Now().Add(time.Second)
			for {
				got, _, _, err := s.GetUserTraffic(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				if got[a.ID] == want[a.ID] && got[b.ID] == want[b.ID] {
					t.Logf("exact user totals %v", got)
					break
				}
				if time.Now().After(limit) {
					t.Fatalf("totals %v want %v", got, want)
				}
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
}
