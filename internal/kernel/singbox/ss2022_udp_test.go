package singbox

import (
	"context"
	"encoding/base64"
	"errors"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/sagernet/sing-shadowsocks/shadowaead_2022"
)

func TestSS2022UDPRevocationKeepsSurvivingUserAccounting(t *testing.T) {
	for _, cipher := range []string{"2022-blake3-aes-128-gcm", "2022-blake3-aes-256-gcm"} {
		t.Run(cipher, func(t *testing.T) {
			keySize := ss2022Methods[cipher].size
			serverKey := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")[:keySize])
			node := &model.NodeSpec{Protocol: "shadowsocks", Cipher: cipher, ServerKey: serverKey,
				ListenIP: "127.0.0.1", ServerPort: freeTestPort(t),
				CustomRoutes: []map[string]any{{"ip_cidr": []string{"127.0.0.1/32"}, "outbound": "direct"}}}
			core := New(config.KernelConfig{Type: "singbox", ConfigDir: t.TempDir(), LogLevel: "error"})
			if err := core.Start(node, testUsers[:2], kernel.TLSCert{}); err != nil {
				t.Fatal(err)
			}
			defer core.Stop()
			target := udpLoopback(t)
			dial := func(user model.UserSpec) net.PacketConn {
				t.Helper()
				userKey := base64.StdEncoding.EncodeToString([]byte(user.UUID)[:keySize])
				method, err := shadowaead_2022.NewWithPassword(cipher, serverKey+":"+userKey, time.Now)
				if err != nil {
					t.Fatal(err)
				}
				raw, err := net.Dial("udp4", net.JoinHostPort(node.ListenIP, strconv.Itoa(node.ServerPort)))
				if err != nil {
					t.Fatal(err)
				}
				client := method.DialPacketConn(raw)
				t.Cleanup(func() { client.Close() })
				return client
			}
			a, b := testUsers[0], testUsers[1]
			sessionA, sessionB := dial(a), dial(b)
			want := map[int][2]int64{}
			exchange := func(client net.PacketConn, userID int, message string) {
				t.Helper()
				deadline := time.Now().Add(3 * time.Second)
				if err := client.SetDeadline(deadline); err != nil {
					t.Fatal(err)
				}
				if err := target.SetDeadline(deadline); err != nil {
					t.Fatal(err)
				}
				if _, err := client.WriteTo([]byte(message), target.LocalAddr()); err != nil {
					t.Fatal(err)
				}
				var buf [2048]byte
				n, peer, err := target.ReadFromUDP(buf[:])
				if err != nil || string(buf[:n]) != message {
					t.Fatalf("target received %q, want %q: %v", buf[:n], message, err)
				}
				reply := "udp reply: " + message
				if _, err := target.WriteToUDP([]byte(reply), peer); err != nil {
					t.Fatal(err)
				}
				n, _, err = client.ReadFrom(buf[:])
				if err != nil || string(buf[:n]) != reply {
					t.Fatalf("user %d received %q, want %q: %v", userID, buf[:n], reply, err)
				}
				count := want[userID]
				want[userID] = [2]int64{count[0] + int64(len(message)), count[1] + int64(len(reply))}
			}
			checkTotals := func() {
				t.Helper()
				for deadline := time.Now().Add(time.Second); ; {
					got, _, _, err := core.GetUserTraffic(context.Background())
					if err != nil {
						t.Fatal(err)
					}
					if len(got) == 2 && got[a.ID] == want[a.ID] && got[b.ID] == want[b.ID] {
						return
					}
					if time.Now().After(deadline) {
						t.Fatalf("per-user upload/download = %v, want %v", got, want)
					}
					time.Sleep(5 * time.Millisecond)
				}
			}
			exchange(sessionA, a.ID, "first user")
			exchange(sessionB, b.ID, "second user before removal")
			checkTotals()
			if removed, err := core.RemoveUsers([]model.UserSpec{a}); err != nil || removed != 1 {
				t.Fatalf("removed %d users: %v", removed, err)
			}
			exchange(sessionB, b.ID, "same session after moving to index zero")
			revoked := dial(a)
			if _, err := revoked.WriteTo([]byte("revoked"), target.LocalAddr()); err != nil {
				t.Fatal(err)
			}
			if err := target.SetReadDeadline(time.Now().Add(300 * time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			var buf [128]byte
			if n, _, err := target.ReadFromUDP(buf[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("target received %q after revocation: %v", buf[:n], err)
			}
			exchange(dial(b), b.ID, "new authorized session")
			checkTotals()
		})
	}
}
