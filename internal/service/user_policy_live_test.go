package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-vmess/vless"
	M "github.com/sagernet/sing/common/metadata"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/controlplane"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
)

// The kernel has already installed the candidate. Delay its acknowledgement
// so real connections can exercise the restrictive policy during that window.
type delayedUserUpdate struct {
	kernel.Kernel
	entered chan struct{}
	release chan struct{}
	fail    atomic.Bool
}

func (k *delayedUserUpdate) UpdateUsers(users []model.UserSpec) (int, int, error) {
	a, r, err := k.Kernel.UpdateUsers(users)
	close(k.entered)
	<-k.release
	if k.fail.Load() {
		return a, r, errors.New("test update rejected")
	}
	return a, r, err
}
func (k *delayedUserUpdate) Start(n *model.NodeSpec, u []model.UserSpec, c kernel.TLSCert) error {
	if k.fail.Load() {
		return errors.New("test restart rejected")
	}
	return k.Kernel.Start(n, u, c)
}

func liveDeviceService(t *testing.T, kind string) (*Service, *model.NodeSpec, model.UserSpec, func(string, string) net.Conn) {
	t.Helper()
	listen := func() net.Listener {
		t.Helper()
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	echo := listen()
	t.Cleanup(func() { echo.Close() })
	go func() {
		for {
			c, e := echo.Accept()
			if e != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	port := listen()
	addr := port.Addr().String()
	nc := &model.NodeSpec{Protocol: "vless", ListenIP: "127.0.0.1", Network: "tcp", ServerPort: port.Addr().(*net.TCPAddr).Port}
	port.Close()
	a := model.UserSpec{ID: 1, UUID: "11111111-1111-4111-8111-111111111111", SpeedLimit: 1, DeviceLimit: 1}
	cfg := &config.Config{Kernel: config.KernelConfig{Type: kind, ConfigDir: t.TempDir(), LogLevel: "error"}}
	if kind == "xray" {
		nc.CustomRoutes = []map[string]any{{"type": "field", "ip": []string{"127.0.0.1/32"}, "outboundTag": "direct"}}
		cfg.Kernel.CustomOutbound = []map[string]any{{"tag": "direct", "protocol": "freedom", "settings": map[string]any{"finalRules": []any{map[string]any{"action": "allow", "ip": []string{"127.0.0.1/32"}}}}}}
	} else {
		nc.CustomRoutes = []map[string]any{{"ip_cidr": []string{"127.0.0.1/32"}, "outbound": "direct"}}
	}
	if kind == "standalone" {
		cfg.Kernel.Type = "singbox"
		cfg.Standalone = &config.StandaloneConfig{Enabled: true, Node: config.StandaloneNodeConfig{
			Protocol: nc.Protocol, ListenIP: nc.ListenIP, ServerPort: nc.ServerPort, Network: nc.Network,
			CustomRouteRules: []config.StandaloneCustomRouteRule{{
				Match:  config.StandaloneRouteMatch{IPCIDRs: []string{"127.0.0.1/32"}},
				Action: config.StandaloneRouteAction{Type: "route", Target: "direct"},
			}},
		}, Users: []config.StandaloneUser{{ID: a.ID, UUID: a.UUID, DeviceLimit: 1}}}
	}
	s := newService(cfg, nil)
	s.source = &zeroUserCertControlPlane{bootstrap: controlplane.Bootstrap{Config: nc, Users: []model.UserSpec{a}}}
	if cfg.IsStandalone() {
		s.source = controlplane.NewLocalControlPlane(cfg)
		s.sink = controlplane.NewLocalControlPlane(cfg)
	}
	if err := s.initialSetup(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.stopKernel)
	open := func(user, ip string) net.Conn {
		d := net.Dialer{Timeout: time.Second, LocalAddr: &net.TCPAddr{IP: net.ParseIP(ip)}}
		raw, e := d.Dial("tcp4", addr)
		if e != nil {
			return nil
		}
		raw.SetDeadline(time.Now().Add(2 * time.Second))
		client, e := vless.NewClient(user, "", nil)
		if e != nil {
			raw.Close()
			t.Error(e)
			return nil
		}
		conn, e := client.DialConn(raw, M.ParseSocksaddr(echo.Addr().String()))
		if e == nil {
			_, e = conn.Write([]byte("p"))
		}
		var data [1]byte
		if e == nil {
			_, e = io.ReadFull(conn, data[:])
		}
		if e != nil || data[0] != 'p' {
			raw.Close()
			return nil
		}
		raw.SetDeadline(time.Time{})
		return conn
	}

	return s, nc, a, open
}

func TestDeviceLimitService(t *testing.T) {
	for _, kind := range []string{"singbox", "xray"} {
		t.Run(kind, func(t *testing.T) {
			s, nc, a, open := liveDeviceService(t, kind)
			check := func(want uint64) {
				t.Helper()
				local := s.limiter.SnapshotMetrics().DeviceLimitEvents
				reported := s.wsMetrics()["limits"].(map[string]any)["device_limit_events"]
				t.Logf("device rejections: local=%d metrics=%v", local, reported)
				if local != want || reported != want {
					t.Errorf("device rejections: local=%d metrics=%v want=%d", local, reported, want)
				}
			}
			connect := func(ip string, allowed bool) net.Conn {
				t.Helper()
				c := open(a.UUID, ip)
				if (c != nil) != allowed {
					if c != nil {
						c.Close()
					}
					t.Fatalf("source %s allowed=%v want=%v", ip, c != nil, allowed)
				}
				return c
			}
			const first, second = "127.0.0.1", "127.0.0.2"
			c := connect(first, true)
			defer c.Close()
			connect(first, true).Close()
			check(0)
			for n := uint64(1); n <= 2; n++ {
				connect(second, false)
				check(n)
			}
			c.SetDeadline(time.Now().Add(2 * time.Second))
			if _, err := c.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
			var reply [1]byte
			if _, err := io.ReadFull(c, reply[:]); err != nil || reply[0] != 'x' {
				t.Fatalf("original stream: %v %q", err, reply)
			}
			c.Close()
			waitReleased := func(ip string) {
				t.Helper()
				deadline := time.Now().Add(4 * time.Second)
				for {
					_, alive, _, err := s.kernel.GetUserTraffic(context.Background())
					if err != nil {
						t.Fatal(err)
					}
					if !alive[a.ID][ip] {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("source still registered: %s", ip)
					}
					time.Sleep(time.Millisecond)
				}
			}
			waitReleased(first)
			connect(second, true).Close()
			waitReleased(second)
			check(2)
			users := []model.UserSpec{a}
			if err := s.kernel.Reload(nc, users, s.cert.TLSCert()); err != nil {
				t.Fatal(err)
			}
			check(2)
			c = connect(first, true)
			connect(second, false)
			c.Close()
			check(3)
			s.stopKernel()
			if !s.startKernel(nc, users) {
				t.Fatal("restart failed")
			}
			check(3)
			c = connect(first, true)
			connect(second, false)
			c.Close()
			check(4)
		})
	}
}

func TestManagedPoliciesWaitForKernelAcknowledgement(t *testing.T) {
	for _, kind := range []string{"singbox", "xray"} {
		for _, failure := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fail=%t", kind, failure), func(t *testing.T) {
				s, nc, a, open := liveDeviceService(t, kind)
				b := model.UserSpec{ID: 2, UUID: "22222222-2222-4222-8222-222222222222", SpeedLimit: 2}
				if !failure {
					verifyWireConfigProtection(t, s, nc, a, b, open, false)
					verifyWireConfigProtection(t, s, nc, a, b, open, true)
				}
				existing := open(a.UUID, "127.0.0.1")
				if existing == nil {
					t.Fatal("original account unreachable")
				}
				defer existing.Close()
				if !failure {
					// The old listener must not grant b on a user-only poll or WS delta
					// after a transport mismatch. Only a paired recovery permits b.
					ctx := context.Background()
					s.handleWSEvent(ctx, controlplane.Event{Type: controlplane.EventConfigPending})
					users := []model.UserSpec{a, b}
					users[0].DeviceLimit = 4
					committed := false
					s.applyPullResult(ctx, pullResult{users: users, userHash: computeUserHash(users),
						configMutSeq: s.configMutSeq, commitUsers: func() { committed = true }})
					s.applyUserDelta(ctx, "add", []model.UserSpec{b})
					if conn := open(b.UUID, "127.0.0.1"); conn != nil {
						conn.Close()
						t.Fatal("old listener granted a pending account")
					}
					if limit, ok := s.userPolicy.DeviceLimit(a.ID, a.UUID); !ok || limit != 1 || committed {
						t.Fatal("old listener relaxed the quota or confirmed a partial list")
					}
					s.applyPullResult(ctx, pullResult{configConfirmed: true, users: users, userHash: computeUserHash(users),
						configMutSeq: s.configMutSeq, userMutSeq: s.userMutSeq, commitUsers: func() { committed = true }})
					conn := open(b.UUID, "127.0.0.1")
					if conn == nil || !committed || s.configPending {
						t.Fatal("full recovery failed to grant b")
					}
					conn.Close()
					if !s.applyUserUpdate(ctx, []model.UserSpec{a}, computeUserHash([]model.UserSpec{a})) {
						t.Fatal("reset fixture")
					}
				}
				k := &delayedUserUpdate{Kernel: s.kernel, entered: make(chan struct{}), release: make(chan struct{})}
				s.kernel = k
				target := []model.UserSpec{a, b}
				target[0].SpeedLimit = 8
				target[0].DeviceLimit = 3
				done := make(chan bool, 1)
				go func() { done <- s.applyUserUpdate(context.Background(), target, computeUserHash(target)) }()
				<-k.entered
				check := func(user, ip string, want bool) {
					t.Helper()
					c := open(user, ip)
					if c != nil {
						c.Close()
					}
					if (c != nil) != want {
						t.Errorf("connection for test user %s from %s = %t, want %t", user[:1], ip, c != nil, want)
					}
				}
				check(a.UUID, "127.0.0.2", false)
				if got := s.limiter.SnapshotMetrics().DeviceLimitEvents; got != 1 {
					t.Errorf("old cap: got %d rejections", got)
				}
				check(b.UUID, "127.0.0.1", false)
				if got := s.speedTracker.GetLimiter(a.UUID); got == nil || got.Limit() != 125000 {
					t.Error("existing rate expanded before confirmation")
				}
				// Drain more than an initial one-second burst while the old cap
				// still applies. Xray also keeps the pre-update stream open.
				payload := bytes.Repeat([]byte{'p'}, 192*1024)
				roundTrip := func(c net.Conn) time.Duration {
					t.Helper()
					if c == nil {
						t.Error("expected open stream")
						return 0
					}
					c.SetDeadline(time.Now().Add(8 * time.Second))
					defer c.SetDeadline(time.Time{})
					started := time.Now()
					if _, err := c.Write(payload); err != nil {
						t.Error(err)
						return 0
					}
					got := make([]byte, len(payload))
					if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(got, payload) {
						t.Errorf("echo did not match: %v", err)
						return 0
					}
					return time.Since(started)
				}
				if !failure {
					stream := existing
					if kind != "xray" {
						stream = open(a.UUID, "127.0.0.1")
						if stream != nil {
							defer stream.Close()
						}
					}
					elapsed := roundTrip(stream)
					t.Logf("unconfirmed 1 Mbps account: 192 KiB echo in %s", elapsed)
					if elapsed < 350*time.Millisecond {
						t.Error("early rate increase on active stream")
					}
				}
				k.fail.Store(failure)
				close(k.release)
				ok := <-done
				if ok == failure {
					t.Fatalf("apply=%v, failure=%v", ok, failure)
				}
				if failure {
					check(b.UUID, "127.0.0.1", false)
					if limit, valid := s.userPolicy.DeviceLimit(a.ID, a.UUID); !valid || limit != 1 {
						t.Fatal("failed update relaxed confirmed policy")
					}
					if _, valid := s.userPolicy.DeviceLimit(b.ID, b.UUID); valid {
						t.Fatal("failed update confirmed new account")
					}
					if got := s.limiter.SnapshotMetrics().DeviceLimitEvents; got != 1 {
						t.Errorf("rollback: got %d rejections", got)
					}
					k.fail.Store(false)
					if !s.applyUserUpdate(context.Background(), target, computeUserHash(target)) {
						t.Fatal("retry failed")
					}
				}
				check(a.UUID, "127.0.0.2", true)
				check(b.UUID, "127.0.0.1", true)
				if got := s.limiter.SnapshotMetrics().DeviceLimitEvents; got != 1 {
					t.Errorf("authorization or retry changed count: %d", got)
				}
				if !failure && kind == "xray" {
					t.Logf("confirmed 8 Mbps account, original connection: 192 KiB echo in %s", roundTrip(existing))
				}
				if got := s.speedTracker.GetLimiter(a.UUID); got == nil || got.Limit() != 1000000 {
					t.Error("confirmed rate did not advance")
				}
			})
		}
	}
}

func TestDeviceLimitConcurrentRejections(t *testing.T) {
	for _, kind := range []string{"singbox", "xray"} {
		t.Run(kind, func(t *testing.T) {
			s, _, a, open := liveDeviceService(t, kind)
			first := open(a.UUID, "127.0.0.1")
			if first == nil {
				t.Fatal("missing first connection")
			}
			defer first.Close()
			results := make(chan net.Conn, 32)
			start := make(chan struct{})
			for i := range cap(results) {
				go func() { <-start; results <- open(a.UUID, fmt.Sprintf("127.0.0.%d", i+2)) }()
			}
			close(start)
			tick := time.NewTicker(time.Millisecond)
			defer tick.Stop()
			var last uint64
			for remaining := cap(results); remaining > 0; {
				select {
				case c := <-results:
					if c != nil {
						c.Close()
						t.Error("unexpected successful admission")
					}
					remaining--
				case <-tick.C:
				}
				got := s.limiter.SnapshotMetrics().DeviceLimitEvents
				if got < last {
					t.Errorf("counter went backwards: %d -> %d", last, got)
				}
				last = got
			}
			_, ips, n, err := s.kernel.GetUserTraffic(t.Context())
			if last != 32 || err != nil || n != 1 || len(ips[a.ID]) != 1 || !ips[a.ID]["127.0.0.1"] {
				t.Fatalf("events=%d connections=%d IPs=%v error=%v", last, n, ips, err)
			}
			first.SetDeadline(time.Now().Add(2 * time.Second))
			if _, err := first.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
			var reply [1]byte
			if _, err := io.ReadFull(first, reply[:]); err != nil || reply[0] != 'x' {
				t.Fatal("original connection lost")
			}
		})
	}
}
