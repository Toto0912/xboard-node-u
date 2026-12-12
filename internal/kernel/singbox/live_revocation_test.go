package singbox

import (
	"context"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/sagernet/sing-vmess/vless"
	singM "github.com/sagernet/sing/common/metadata"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
)

func TestLiveVLESSRevocationLeavesOtherTCPAndUDPUsable(t *testing.T) {
	tcp, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	go func() {
		for {
			c, e := tcp.Accept()
			if e != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	var lock sync.Mutex
	peers := map[string]bool{}
	udp := udpLoopback(t)
	go func() {
		var b [100]byte
		for {
			n, a, e := udp.ReadFromUDP(b[:])
			if e != nil {
				return
			}
			lock.Lock()
			peers[a.String()] = true
			lock.Unlock()
			if string(b[:n]) == "id" {
				_, _ = udp.WriteToUDP([]byte(fmt.Sprintf("%-32s", a.String())), a)
			} else {
				_, _ = udp.WriteToUDP(b[:n], a)
			}
		}
	}()
	node := &model.NodeSpec{Protocol: "vless", Network: "tcp", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t), CustomRoutes: []map[string]any{{"ip_cidr": []string{"127.0.0.1/32"}, "outbound": "direct"}}}
	node.Routes = []model.RouteRule{
		{Action: "resolve", Match: []string{"ordered.test"}, ActionValue: "127.0.0.1:6053"},
		{Action: "resolve", Match: []string{"ordered.test"}, ActionValue: "127.0.0.1:6054"},
	}
	users := []model.UserSpec{{ID: 3, UUID: "11111111-1111-4111-8111-111111111111"}, {ID: 4, UUID: "22222222-2222-4222-8222-222222222222"}}
	k := New(config.KernelConfig{Type: "singbox", ConfigDir: t.TempDir(), LogLevel: "error"})
	if e := k.Start(node, users, kernel.TLSCert{}); e != nil {
		t.Fatal(e)
	}
	defer k.Stop()
	connect := func(user model.UserSpec, packet bool) net.Conn {
		t.Helper()
		raw, e := net.DialTimeout("tcp4", net.JoinHostPort(node.ListenIP, strconv.Itoa(node.ServerPort)), time.Second)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { raw.Close() })
		cl, e := vless.NewClient(user.UUID, "", nil)
		if e != nil {
			t.Fatal(e)
		}
		var c net.Conn
		if packet {
			c, e = cl.DialEarlyPacketConn(raw, singM.SocksaddrFromNet(udp.LocalAddr()))
		} else {
			c, e = cl.DialEarlyConn(raw, singM.SocksaddrFromNet(tcp.Addr()))
		}
		if e != nil {
			t.Fatal(e)
		}
		return c
	}
	roundtrip := func(c net.Conn) bool {
		if e := c.SetDeadline(time.Now().Add(time.Second)); e != nil {
			return false
		}
		if _, e := c.Write([]byte("ok")); e != nil {
			return false
		}
		var b [2]byte
		_, e := io.ReadFull(c, b[:])
		return e == nil && string(b[:]) == "ok"
	}
	var opened [2][2]net.Conn
	for i, u := range users {
		for j := 0; j < 2; j++ {
			c := connect(u, j == 1)
			if !roundtrip(c) {
				t.Fatalf("initial user %d protocol %d", i, j)
			}
			opened[i][j] = c
		}
	}
	// Routing changes must keep the original endpoints and account exactly
	// the bytes sent over the original sockets while rejecting new sessions.
	peerID := func(c net.Conn) string {
		t.Helper()
		c.SetDeadline(time.Now().Add(time.Second))
		if _, e := c.Write([]byte("id")); e != nil {
			t.Fatal(e)
		}
		var id [32]byte
		if _, e := io.ReadFull(c, id[:]); e != nil {
			t.Fatal(e)
		}
		return string(id[:])
	}
	udpBefore := [2]string{peerID(opened[0][1]), peerID(opened[1][1])}
	reordered := *node
	reordered.Routes = []model.RouteRule{node.Routes[1], node.Routes[0]}
	if err := k.Reload(&reordered, users, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	for i := range users {
		if !roundtrip(opened[i][0]) || peerID(opened[i][1]) != udpBefore[i] {
			t.Fatal("resolver order interrupted live session")
		}
	}
	node = &reordered
	extra := model.UserSpec{ID: 5, UUID: "33333333-3333-4333-8333-333333333333"}
	active := append(append([]model.UserSpec{}, users...), extra)
	original := k.box
	swapped := *node
	swapped.CustomRoutes = []map[string]any{{"ip_cidr": []string{"127.0.0.1/32"}, "outbound": "block"}}
	// Counts follow the successful exchanges. A client read may precede the
	// server counter update, including at the start of the next check.
	expected := map[int][2]int64{}
	addExchange := func(id int, up, down int64) {
		v := expected[id]
		expected[id] = [2]int64{v[0] + up, v[1] + down}
	}
	for _, u := range users {
		addExchange(u.ID, 2+2+2+2+2, 2+2+32+2+32) // TCP, UDP, id, TCP, id
	}
	checkTotals := func(phase string) {
		t.Helper()
		deadline := time.Now().Add(time.Second)
		for {
			got, _, _, err := k.GetUserTraffic(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			ok := true
			for _, u := range users {
				v, want := got[u.ID], expected[u.ID]
				if v == want {
					continue
				}
				if v[0] > want[0] || v[1] > want[1] || time.Now().After(deadline) {
					t.Fatalf("%s user %d counters %v, want %v", phase, u.ID, v, want)
				}
				ok = false
			}
			if ok {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}
	checkSwap := func(target *model.NodeSpec, roster []model.UserSpec, blocked bool) {
		t.Helper()
		checkTotals("before reload")
		ordered := slices.Clone(roster)
		slices.Reverse(ordered)
		if err := k.Reload(target, ordered, kernel.TLSCert{}); err != nil {
			t.Fatal(err)
		}
		if k.box != original || !roundtrip(opened[1][0]) || peerID(opened[1][1]) != udpBefore[1] {
			t.Fatal("live account update caused routing reload to replace active streams")
		}
		addExchange(users[1].ID, 4, 34)
		checkTotals("live exchange")
		for _, udp := range []bool{false, true} {
			if roundtrip(connect(users[1], udp)) == blocked {
				t.Fatal("new connection did not follow updated routing")
			}
		}
		if !blocked {
			addExchange(users[1].ID, 4, 4)
		}
	}
	if _, err := k.AddUsers([]model.UserSpec{extra}); err != nil {
		t.Fatal(err)
	}
	if !roundtrip(connect(extra, false)) {
		t.Fatal("add did not authorize account")
	}
	checkSwap(&swapped, active, true)
	if _, err := k.RemoveUsers([]model.UserSpec{extra}); err != nil {
		t.Fatal(err)
	}
	checkSwap(node, users, false)
	if roundtrip(connect(extra, false)) {
		t.Fatal("removed account authorized")
	}
	if _, _, err := k.UpdateUsers(active); err != nil {
		t.Fatal(err)
	}
	checkSwap(&swapped, active, true)
	if _, _, err := k.UpdateUsers(users); err != nil {
		t.Fatal(err)
	}
	checkSwap(node, users, false)
	checkTotals("before block")
	lock.Lock()
	peerCount := len(peers)
	lock.Unlock()
	reject := *node
	reject.CustomRoutes = []map[string]any{{"ip_cidr": []string{"127.0.0.1/32"}, "outbound": "block"}}
	if err := k.Reload(&reject, users, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	for i, u := range users {
		for j := 0; j < 2; j++ {
			if !roundtrip(opened[i][j]) || roundtrip(connect(u, j == 1)) {
				t.Fatalf("routing change user %d transport %d", i, j)
			}
		}
	}
	lock.Lock()
	afterPeers := len(peers)
	lock.Unlock()
	if afterPeers != peerCount {
		t.Fatalf("UDP session changed: %d -> %d", peerCount, afterPeers)
	}
	for _, u := range users {
		addExchange(u.ID, 4, 4)
	}
	checkTotals("after block")
	for i, id := range udpBefore {
		if peerID(opened[i][1]) != id {
			t.Fatalf("UDP peer changed for user %d", i)
		}
	}
	if err := k.Reload(node, users, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	for j := 0; j < 2; j++ {
		if !roundtrip(connect(users[1], j == 1)) {
			t.Fatal("removing block failed")
		}
	}
	if _, _, err := k.UpdateUsers(users[1:]); err != nil {
		t.Fatal(err)
	}
	for j := 0; j < 2; j++ {
		if roundtrip(opened[0][j]) || !roundtrip(opened[1][j]) || roundtrip(connect(users[0], j == 1)) {
			t.Fatalf("revocation protocol %d", j)
		}
	}
	tr, _, _, err := k.GetUserTraffic(context.Background())
	if err != nil || tr[3][0] == 0 || tr[4][0] == 0 {
		t.Fatalf("traffic %v %v", tr, err)
	}
	// Combined credential and structural changes still go through a full reload.
	again := *node
	if _, _, err = k.UpdateUsers(users); err != nil {
		t.Fatal(err)
	}
	revoked := connect(users[0], false)
	if !roundtrip(revoked) {
		t.Fatal("re-added test account could not connect")
	}
	again.ServerPort = freeTestPort(t)
	previous := k.box
	if err = k.Reload(&again, users[1:], kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	node = &again
	if k.box == previous || roundtrip(revoked) || roundtrip(connect(users[0], false)) || !roundtrip(connect(users[1], false)) {
		t.Fatal("structural reload/revocation failed")
	}

}
