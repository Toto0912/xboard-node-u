package service

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/controlplane"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/sagernet/sing-shadowsocks/shadowaead"
	"github.com/sagernet/sing-vmess/vless"
	M "github.com/sagernet/sing/common/metadata"
)

func startRosterFixture(t *testing.T, kind, proto string, customFile ...string) (*Service, *model.NodeSpec, []model.UserSpec) {
	t.Helper()
	port, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	n := &model.NodeSpec{Protocol: proto, ListenIP: "127.0.0.1", ServerPort: port.Addr().(*net.TCPAddr).Port}
	port.Close()
	cfg := &config.Config{Kernel: config.KernelConfig{Type: kind, ConfigDir: t.TempDir(), LogLevel: "error"}}
	if len(customFile) > 0 {
		cfg.Kernel.CustomConfig = customFile[0]
	}
	if kind == "xray" {
		n.Cipher = "aes-128-gcm"
		n.CustomRoutes = []map[string]any{{"type": "field", "ip": []string{"127.0.0.1/32"}, "outboundTag": "direct"}}
		cfg.Kernel.CustomOutbound = []map[string]any{{"tag": "direct", "protocol": "freedom", "settings": map[string]any{"finalRules": []any{map[string]any{"action": "allow", "ip": []string{"127.0.0.1/32"}}}}}}
	} else {
		n.Network = "tcp"
		n.CustomRoutes = []map[string]any{{"ip_cidr": []string{"127.0.0.1/32"}, "outbound": "direct"}}
	}
	users := []model.UserSpec{{ID: 7, UUID: "77777777-7777-4777-8777-777777777777"}, {ID: 2, UUID: "22222222-2222-4222-8222-222222222222"}}
	s := newService(cfg, nil)
	s.source = &zeroUserCertControlPlane{bootstrap: controlplane.Bootstrap{Config: n, Users: users}}
	if err := s.initialSetup(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.stopKernel)
	return s, n, users
}

func rosterUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestWSRosterThenRouteKeepsManagedSessions(t *testing.T) {
	s, n, users := startRosterFixture(t, "singbox", "vless")
	ctx := context.Background()
	echo, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			c, e := echo.Accept()
			if e != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	udp := rosterUDP(t)
	dial := func(u model.UserSpec, packet bool, source string) net.Conn {
		t.Helper()
		d := net.Dialer{Timeout: time.Second, LocalAddr: &net.TCPAddr{IP: net.ParseIP(source)}}
		raw, e := d.Dial("tcp4", net.JoinHostPort(n.ListenIP, strconv.Itoa(n.ServerPort)))
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { raw.Close() })
		client, e := vless.NewClient(u.UUID, "", nil)
		if e != nil {
			t.Fatal(e)
		}
		var c net.Conn
		if packet {
			c, e = client.DialEarlyPacketConn(raw, M.SocksaddrFromNet(udp.LocalAddr()))
		} else {
			c, e = client.DialEarlyConn(raw, M.SocksaddrFromNet(echo.Addr()))
		}
		if e != nil {
			t.Fatal(e)
		}
		return c
	}
	ping := func(c net.Conn) bool {
		c.SetDeadline(time.Now().Add(time.Second))
		if _, e := c.Write([]byte("ok")); e != nil {
			return false
		}
		var buf [2]byte
		_, e := io.ReadFull(c, buf[:])
		return e == nil && string(buf[:]) == "ok"
	}
	tcp, packet := dial(users[0], false, "127.0.0.1"), dial(users[0], true, "127.0.0.1")
	packetPeer := func() string {
		t.Helper()
		deadline := time.Now().Add(time.Second)
		packet.SetDeadline(deadline)
		udp.SetDeadline(deadline)
		if _, e := packet.Write([]byte("up")); e != nil {
			t.Fatal(e)
		}
		var b [32]byte
		count, peer, e := udp.ReadFromUDP(b[:])
		if e != nil || string(b[:count]) != "up" {
			t.Fatalf("UDP upload: %v", e)
		}
		if _, e = udp.WriteToUDP([]byte("dn"), peer); e != nil {
			t.Fatal(e)
		}
		count, e = packet.Read(b[:])
		if e != nil || string(b[:count]) != "dn" {
			t.Fatalf("UDP download: %v", e)
		}
		return peer.String()
	}
	if !ping(tcp) {
		t.Fatal("initial TCP session")
	}
	peer := packetPeer()
	update := func(e controlplane.Event) { s.handleWSEvent(ctx, e) }
	route := func(block bool) {
		candidate := *n
		if block {
			candidate.CustomRoutes = []map[string]any{{"ip_cidr": []string{"127.0.0.1/32"}, "outbound": "block"}}
		}
		update(controlplane.Event{Type: controlplane.EventSyncConfig, Config: &candidate})
		if s.configPending {
			t.Fatal("route was not applied")
		}
		before, _, _, err := s.kernel.GetUserTraffic(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !ping(tcp) || packetPeer() != peer {
			t.Fatal("route change interrupted an existing session")
		}
		after, _, _, err := s.kernel.GetUserTraffic(ctx)
		id := users[0].ID
		if err != nil || after[id] != [2]int64{before[id][0] + 4, before[id][1] + 4} {
			t.Fatalf("traffic %v -> %v: %v", before[id], after[id], err)
		}
		if ping(dial(users[0], false, "127.0.0.1")) == block {
			t.Fatal("new stream ignored route")
		}
	}
	u := users[0]
	u.DeviceLimit = 1
	u.SpeedLimit = 2
	update(controlplane.Event{Type: controlplane.EventSyncUserDelta, DeltaAction: "add", DeltaUsers: []model.UserSpec{u}})
	if bucket := s.speedTracker.GetLimiter(u.UUID); bucket == nil || bucket.Limit() != 250000 {
		t.Fatal("updated rate not published")
	}
	if ping(dial(u, false, "127.0.0.2")) {
		t.Fatal("device limit not enforced")
	}
	route(true)
	extra := model.UserSpec{ID: 4, UUID: "44444444-4444-4444-8444-444444444444"}
	update(controlplane.Event{Type: controlplane.EventSyncUserDelta, DeltaAction: "add", DeltaUsers: []model.UserSpec{extra}})
	route(false)
	if !ping(dial(extra, false, "127.0.0.1")) {
		t.Fatal("new account not installed")
	}
	// Change a policy field as well so the order-independent service hash accepts this full snapshot.
	extra.SpeedLimit = 4
	update(controlplane.Event{Type: controlplane.EventSyncUsers, Users: []model.UserSpec{extra, u, users[1]}})
	route(true)
	update(controlplane.Event{Type: controlplane.EventSyncUserDelta, DeltaAction: "remove", DeltaUsers: []model.UserSpec{extra}})
	route(false)
	if ping(dial(extra, false, "127.0.0.1")) {
		t.Fatal("removed account recovered on route change")
	}
}

func TestTraditionalShadowsocksReconciliationClosesOnlyRevokedUDP(t *testing.T) {
	testShadowsocksUDPWithdrawal(t, false)
}

func TestShadowsocksUUIDRotationClosesOnlyOldUDP(t *testing.T) {
	testShadowsocksUDPWithdrawal(t, true)
}

func testShadowsocksUDPWithdrawal(t *testing.T, rotate bool) {
	t.Helper()
	s, n, users := startRosterFixture(t, "xray", "shadowsocks")
	target := rosterUDP(t)
	client := func(u model.UserSpec, local *net.UDPAddr) net.PacketConn {
		t.Helper()
		m, e := shadowaead.New(n.Cipher, nil, u.UUID)
		if e != nil {
			t.Fatal(e)
		}
		conn, e := net.DialUDP("udp4", local, &net.UDPAddr{IP: net.ParseIP(n.ListenIP), Port: n.ServerPort})
		if e != nil {
			t.Fatal(e)
		}
		pc := m.DialPacketConn(conn)
		t.Cleanup(func() { pc.Close() })
		return pc
	}
	exchange := func(c net.PacketConn, msg string) string {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		c.SetDeadline(deadline)
		target.SetDeadline(deadline)
		if _, e := c.WriteTo([]byte(msg), target.LocalAddr()); e != nil {
			t.Fatal(e)
		}
		var b [100]byte
		n, peer, e := target.ReadFromUDP(b[:])
		if e != nil || string(b[:n]) != msg {
			t.Fatalf("target: %q %v", b[:n], e)
		}
		if _, e = target.WriteToUDP(b[:n], peer); e != nil {
			t.Fatal(e)
		}
		n, _, e = c.ReadFrom(b[:])
		if e != nil || string(b[:n]) != msg {
			t.Fatalf("client: %q %v", b[:n], e)
		}
		return peer.String()
	}
	old, keep := client(users[0], nil), client(users[1], nil)
	oldPeer, err := net.ResolveUDPAddr("udp4", exchange(old, "first"))
	if err != nil {
		t.Fatal(err)
	}
	peer := exchange(keep, "second")
	roster := users[1:]
	reuse := users[1]
	if rotate {
		reuse = users[0]
		reuse.UUID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		roster = []model.UserSpec{reuse, users[1]}
	}
	committed := false
	s.applyPullResult(context.Background(), pullResult{users: roster, userHash: computeUserHash(roster), commitUsers: func() { committed = true }})
	if !committed {
		t.Fatal("authoritative roster was not acknowledged")
	}
	for _, c := range []net.PacketConn{old, client(users[0], nil)} {
		if _, err := c.WriteTo([]byte("withdrawn"), target.LocalAddr()); err != nil {
			t.Fatal(err)
		}
	}
	target.SetReadDeadline(time.Now().Add(350 * time.Millisecond))
	var b [100]byte
	if count, _, err := target.ReadFrom(b[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("unexpected packet %q: %v", b[:count], err)
	}
	if exchange(keep, "still open") != peer {
		t.Fatal("unaffected UDP association replaced")
	}
	exchange(client(users[1], nil), "listener open")
	if _, err := target.WriteToUDP([]byte("late reply"), oldPeer); err != nil {
		t.Fatal(err)
	}
	old.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
	if count, _, err := old.ReadFrom(b[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("revoked association received %d downstream bytes: %v", count, err)
	}
	local := old.LocalAddr().(*net.UDPAddr)
	old.Close()
	exchange(client(reuse, local), "peer port reused")

}

func TestFailedXrayRotationRequiresSuccessfulReconciliation(t *testing.T) {
	s, _, users := startRosterFixture(t, "xray", "vless")
	ctx := context.Background()
	pull := func(uuid string) bool {
		target := append([]model.UserSpec(nil), users...)
		target[0].UUID = uuid
		committed := false
		s.applyPullResult(ctx, pullResult{users: target, userHash: computeUserHash(target), commitUsers: func() { committed = true }, configMutSeq: s.configMutSeq, userMutSeq: s.userMutSeq})
		return committed
	}
	if pull("this-is-an-invalid-uuid-too-long-to-be-a-custom-id") || !s.usersNeedsReapply {
		t.Fatal("failed roster confirmed")
	}
	if s.kernel.IsRunning() && computeUserHash(s.appliedState.Users) != computeUserHash(users[1:]) {
		t.Fatal("rollback restored an unconfirmed account")
	}
	if !pull("88888888-8888-4888-8888-888888888888") || !s.kernel.IsRunning() || s.usersNeedsReapply {
		t.Fatal("corrected roster was not applied")
	}
}
