package xray

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
	metadata "github.com/sagernet/sing/common/metadata"
	network "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/protocol/socks"
	"github.com/xtls/xray-core/common/mux"
	xcore "github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/infra/conf/serial"
)

type m7Echo struct {
	socket *net.UDPConn
	peers  chan int
}

func m7NewEcho(t *testing.T) *m7Echo {
	t.Helper()
	sock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	e := &m7Echo{socket: sock, peers: make(chan int, 8)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		buffer := make([]byte, 512)
		for {
			n, addr, err := sock.ReadFromUDP(buffer)
			if err != nil {
				return
			}
			if _, err = sock.WriteToUDP(buffer[:n], addr); err != nil {
				return
			}
			e.peers <- addr.Port
		}
	}()
	t.Cleanup(func() { _ = sock.Close(); <-done })
	return e
}

func m7Pool(reg *mux.XUDPRegistry) map[*mux.XUDP]bool {
	reg.Lock()
	defer reg.Unlock()
	result := make(map[*mux.XUDP]bool)
	for _, association := range reg.Map {
		result[association] = true
	}
	return result
}

func m7NewAssociation(t *testing.T, reg *mux.XUDPRegistry) *mux.XUDP {
	t.Helper()
	var added []*mux.XUDP
	for association := range m7Pool(reg) {
		added = append(added, association)
	}
	if len(added) != 1 {
		t.Fatalf("expected one natural pool allocation, observed %d", len(added))
	}
	return added[0]
}

func m7RegistryCount(server *Xray, id int) int {
	d := server.limitDispatcher
	d.mu.RLock()
	defer d.mu.RUnlock()
	group := d.managedSessions[userEmail(id)]
	if group == nil {
		return 0
	}
	return len(group.conns)
}

func m7StartLocalClient(t *testing.T, serverPort, echoPort int, user model.UserSpec) (net.PacketConn, func()) {
	t.Helper()
	localPort := freeTestPort(t)
	definition := M{
		"log":       M{"loglevel": "error"},
		"inbounds":  []M{{"listen": "127.0.0.1", "port": localPort, "protocol": "socks", "settings": M{"auth": "noauth", "udp": true}}},
		"outbounds": []M{{"protocol": "vless", "settings": M{"vnext": []M{{"address": "127.0.0.1", "port": serverPort, "users": []M{{"id": user.UUID, "encryption": "none"}}}}}, "mux": M{"enabled": true, "concurrency": 4, "xudpConcurrency": 2}}},
	}
	raw, err := json.Marshal(definition)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := serial.LoadJSONConfig(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	client, err := xcore.New(parsed)
	if err != nil {
		t.Fatal(err)
	}
	closeClient := sync.OnceFunc(func() { _ = client.Close() })
	t.Cleanup(closeClient)
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	dialer := socks.NewClient(network.SystemDialer, metadata.ParseSocksaddrHostPort("127.0.0.1", uint16(localPort)), socks.Version5, "", "")
	conn, err := dialer.ListenPacket(context.Background(), metadata.ParseSocksaddrHostPort("127.0.0.1", uint16(echoPort)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, closeClient
}

func m7AuthorizedEcho(t *testing.T, conn net.PacketConn, echo *m7Echo, tag string) int {
	t.Helper()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.WriteTo([]byte(tag), echo.socket.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	var b [96]byte
	n, _, err := conn.ReadFrom(b[:])
	if err != nil {
		t.Fatal(err)
	}
	if string(b[:n]) != tag {
		t.Fatal("unexpected control reply")
	}
	select {
	case p := <-echo.peers:
		return p
	case <-time.After(time.Second):
		t.Fatal("no echo observation")
	}
	return 0
}

// The administrative observation after the roster change only reads ownership
// and open-file metadata for A. The independent B control stays authorized.
func TestM7AdministrativeSocketOwnership(t *testing.T) {
	for _, parked := range []bool{false, true} {
		modes := []string{"rotate", "delete-full", "delete-delta"}
		if parked {
			modes = append(modes, "recover")
		}
		for _, mode := range modes {
			t.Run(fmt.Sprintf("%s/parked=%t", mode, parked), func(t *testing.T) {
				a := model.UserSpec{ID: 61, UUID: "11111111-1111-4111-8111-111111111111"}
				b := model.UserSpec{ID: 62, UUID: "22222222-2222-4222-8222-222222222222"}
				initial := []model.UserSpec{a, b}
				n := &model.NodeSpec{Protocol: "vless", Network: "tcp", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t), CustomRoutes: []map[string]any{{"type": "field", "ip": []string{"127.0.0.1/32"}, "outboundTag": "direct"}}}
				policy := new(kernel.UserPolicy)
				policy.Publish(initial)
				server := New(config.KernelConfig{Type: "xray", LogLevel: "error", ConfigDir: t.TempDir(), CustomOutbound: []map[string]any{{"tag": "direct", "protocol": "freedom", "settings": M{"finalRules": []M{{"action": "allow", "ip": []string{"127.0.0.1/32"}}}}}}})
				server.SetUserPolicy(policy)
				if err := server.Start(n, initial, kernel.TLSCert{}); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(server.Stop)
				instance := server.instance
				owner := func(id int) *mux.XUDPRegistry {
					d := server.limitDispatcher
					d.mu.RLock()
					defer d.mu.RUnlock()
					r := d.muxOwners[userEmail(id)]
					if r == nil {
						t.Fatal("missing XUDP owner")
					}
					return r
				}
				users, err := server.getUserManager()
				if err != nil {
					t.Fatal(err)
				}
				oldAccount := users.GetUser(context.Background(), userEmail(a.ID))
				if oldAccount == nil {
					t.Fatal("missing initial account")
				}
				echoA, echoB := m7NewEcho(t), m7NewEcho(t)
				clientA, closeA := m7StartLocalClient(t, n.ServerPort, echoA.socket.LocalAddr().(*net.UDPAddr).Port, a)
				clientB, _ := m7StartLocalClient(t, n.ServerPort, echoB.socket.LocalAddr().(*net.UDPAddr).Port, b)

				portA := m7AuthorizedEcho(t, clientA, echoA, "authorized A control")
				regA := owner(a.ID)
				assocA := m7NewAssociation(t, regA)
				socketA := socketInode(t, portA)

				portB := m7AuthorizedEcho(t, clientB, echoB, "authorized B control")
				regB := owner(b.ID)
				assocB := m7NewAssociation(t, regB)
				socketB := socketInode(t, portB)
				if assocA == assocB || socketA == socketB || !holdsSocket(socketA) || !holdsSocket(socketB) {
					t.Fatal("resource attribution inconclusive")
				}
				aBefore, bBefore := m7RegistryCount(server, a.ID), m7RegistryCount(server, b.ID)
				if aBefore != 1 || bBefore != 1 {
					t.Fatalf("unexpected baseline registered carriers: %d/%d", aBefore, bBefore)
				}
				if parked {
					regA.Lock()
					previous := assocA.Mux
					regA.Unlock()
					if err := previous.Close(false); err != nil {
						t.Fatal(err)
					}
					if mode != "recover" {
						closeA()
					}
					until := time.Now().Add(3 * time.Second)
					for {
						regA.Lock()
						waiting := assocA.Status == mux.Expiring
						regA.Unlock()
						if waiting {
							break
						}
						if time.Now().After(until) {
							t.Fatal("association did not enter recovery")
						}
						time.Sleep(time.Millisecond)
					}
				}
				if mode == "recover" {
					// A valid client can retry during migration, without changing account or destination.
					restoredPort := 0
					limit := time.Now().Add(4 * time.Second)
					for restoredPort == 0 && time.Now().Before(limit) {
						message := []byte("authorized-recovery")
						clientA.SetDeadline(time.Now().Add(120 * time.Millisecond))
						if _, err := clientA.WriteTo(message, echoA.socket.LocalAddr()); err != nil {
							t.Fatal(err)
						}
						var got [128]byte
						n, _, err := clientA.ReadFrom(got[:])
						if err == nil && string(got[:n]) == string(message) {
							restoredPort = <-echoA.peers
						}
					}
					if restoredPort != portA || !m7Pool(regA)[assocA] || !holdsSocket(socketA) {
						t.Fatal("authorized reconnection discarded association")
					}
					return
				}
				target := []model.UserSpec{b}
				if mode == "rotate" {
					next := a
					next.UUID = "33333333-3333-4333-8333-333333333333"
					target = []model.UserSpec{next, b}
				}
				policy.Publish(model.IntersectUsers(initial, target))
				if mode == "delete-delta" {
					_, err = server.RemoveUsers([]model.UserSpec{a})
				} else {
					_, _, err = server.UpdateUsers(target)
				}
				if err != nil {
					t.Fatal(err)
				}
				observedAt := time.Now()
				policy.Publish(target)
				nowA := users.GetUser(context.Background(), userEmail(a.ID))
				if (mode == "rotate") != (nowA != nil) || nowA != nil && nowA.Account.Equals(oldAccount.Account) {
					t.Fatal("native account update did not apply")
				}
				// Allow deferred transport cleanup to settle before inspecting the same inode.
				for holdsSocket(socketA) && time.Since(observedAt) < time.Second {
					time.Sleep(time.Millisecond)
				}
				aAfter, bAfter := m7RegistryCount(server, a.ID), m7RegistryCount(server, b.ID)

				bPeerAfter := m7AuthorizedEcho(t, clientB, echoB, "authorized B continuity")
				t.Logf("%s: oldAccountRemovedOrReplaced=true A registered carriers=%d->%d B=%d->%d A association retained=%v A original UDP fd open=%v B same association=%v B same UDP fd=%v instance unchanged=%v", mode, aBefore, aAfter, bBefore, bAfter, m7Pool(regA)[assocA], holdsSocket(socketA), m7Pool(regB)[assocB], bPeerAfter == portB && holdsSocket(socketB), server.instance == instance)
				if aAfter != 0 || bAfter != 1 || m7Pool(regA)[assocA] || holdsSocket(socketA) || !m7Pool(regB)[assocB] || bPeerAfter != portB || !holdsSocket(socketB) || server.instance != instance {
					t.Fatal("administrative observation differs")
				}
				if mode == "rotate" {
					fresh, _ := m7StartLocalClient(t, n.ServerPort, echoA.socket.LocalAddr().(*net.UDPAddr).Port, target[0])
					m7AuthorizedEcho(t, fresh, echoA, "replacement account")
				}
			})
		}
	}
}
