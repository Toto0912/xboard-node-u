package xray

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/xtls/xray-core/common/protocol"
	xproxy "github.com/xtls/xray-core/proxy"
)

type rotationInstaller struct {
	xproxy.UserManager
	add func() error
}

func (m rotationInstaller) AddUser(context.Context, *protocol.MemoryUser) error { return m.add() }
func (rotationInstaller) RemoveUser(context.Context, string) error              { return nil }

type retryCloseConn struct {
	net.Conn
	fail bool
}

func (c *retryCloseConn) Close() error {
	if c.fail {
		c.fail = false
		return errors.New("injected close failure")
	}
	return c.Conn.Close()
}

func TestAuthenticatedSessionRegistrationAcrossRotation(t *testing.T) {
	for _, proto := range []string{"vless", "shadowsocks"} {
		t.Run(proto, func(t *testing.T) {
			n := &model.NodeSpec{Protocol: proto, Cipher: "aes-128-gcm"}
			old := model.UserSpec{ID: 12, UUID: "22222222-2222-4222-8222-222222222222"}
			next := old
			next.UUID = "33333333-3333-4333-8333-333333333333"
			other := model.UserSpec{ID: 31, UUID: "11111111-1111-4111-8111-111111111111"}
			account := func(u model.UserSpec) *protocol.MemoryUser {
				a, e := toMemoryUser(proto, n, u)
				if e != nil {
					t.Fatal(e)
				}
				return a
			}
			a, b, survivor := account(old), account(next), account(other)
			d := &LimitDispatcher{accounts: map[string]protocol.Account{a.Email: a.Account, survivor.Email: survivor.Account}}
			x := &Xray{limitDispatcher: d}
			resource, peer := net.Pipe()
			defer resource.Close()
			defer peer.Close()
			handle := &retryCloseConn{Conn: resource, fail: true}
			oldCtx, releaseOld := context.WithCancel(context.Background())
			defer releaseOld()
			if !d.registerManagedSession(oldCtx, account(old), handle) {
				t.Fatal("initial registration")
			}
			oldGroup := d.managedSessions[a.Email]
			removed := []model.UserSpec{old}
			prepared := []*protocol.MemoryUser{b}
			// The first drain fails. Even pre-authenticated connections cannot
			// dispatch while this user's native mutation is incomplete.
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if err := x.replaceAccounts(rotationInstaller{add: func() error { t.Fatal("install before drain"); return nil }}, removed, prepared); err == nil {
				t.Fatal("close error ignored")
			}
			if d.registerManagedSession(ctx, a, nil) || d.registerManagedSession(ctx, b, nil) {
				t.Fatal("account opened before successful removal")
			}
			entered, proceed := make(chan struct{}), make(chan struct{})
			done := make(chan error, 1)
			go func() {
				done <- x.replaceAccounts(rotationInstaller{add: func() error { close(entered); <-proceed; return errors.New("injected install failure") }}, removed, prepared)
			}()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("update did not reach installer")
			}
			acceptedOld := d.registerManagedSession(ctx, a, nil)
			acceptedNew := d.registerManagedSession(ctx, b, nil)
			activeOther := d.registerManagedSession(ctx, survivor, nil)
			close(proceed)
			if err := <-done; err == nil || acceptedOld || acceptedNew || !activeOther {
				t.Fatalf("pending/failed install: %v", err)
			}
			if d.registerManagedSession(ctx, b, nil) {
				t.Fatal("failed install published replacement")
			}
			if err := x.replaceAccounts(rotationInstaller{add: func() error { return nil }}, removed, prepared); err != nil {
				t.Fatal(err)
			}
			if d.registerManagedSession(ctx, a, nil) {
				t.Fatal("late old authentication accepted")
			}
			if !d.registerManagedSession(ctx, account(next), handle) {
				t.Fatal("equivalent current credential rejected")
			}
			// Reuse the handle identity deliberately. The old cancellation must
			// touch only its own generation, even after the replacement registers.
			releaseOld()
			for deadline := time.Now().Add(time.Second); ; {
				d.mu.Lock()
				clean := len(oldGroup.conns) == 0
				g := d.managedSessions[b.Email]
				tracked := g != nil && len(g.conns) == 1
				d.mu.Unlock()
				if !tracked {
					t.Fatal("old callback removed current handle")
				}
				if clean {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("old cleanup did not finish")
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}

func TestPartialNativeRotationRequiresAuthoritativeRecovery(t *testing.T) {
	ctx := context.Background()
	initial := []model.UserSpec{{ID: 1, UUID: "11111111-1111-4111-8111-111111111111"}, {ID: 2, UUID: "22222222-2222-4222-8222-222222222222"}}
	target := []model.UserSpec{{ID: 1, UUID: "33333333-3333-4333-8333-333333333333"}, initial[1], {ID: 3, UUID: "44444444-4444-4444-8444-444444444444"}}
	n := &model.NodeSpec{Protocol: "vless", Network: "tcp", ListenIP: "127.0.0.1", ServerPort: reserveFreeTCPPort(t)}
	x := New(config.KernelConfig{Type: "xray", LogLevel: "error", ConfigDir: t.TempDir()})
	if err := x.Start(n, initial, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	defer x.Stop()
	account := func(u model.UserSpec) *protocol.MemoryUser {
		a, err := toMemoryUser("vless", n, u)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	x.mu.Lock()
	manager, err := x.getUserManager()
	x.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	// Seed a native-only duplicate to fail installation partway through a batch.
	duplicate := model.UserSpec{ID: 3, UUID: "55555555-5555-4555-8555-555555555555"}
	if err := manager.AddUser(ctx, account(duplicate)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := x.UpdateUsers(target); !errors.Is(err, kernel.ErrRosterReconciliation) || !x.nativeUsersDirty {
		t.Fatal("incomplete installation was accepted")
	}
	allowed := func(u model.UserSpec) bool { return x.limitDispatcher.registerManagedSession(ctx, account(u), nil) }
	if allowed(initial[0]) || allowed(target[0]) || allowed(target[2]) || allowed(duplicate) || !allowed(initial[1]) {
		t.Fatal("partial install published credentials or blocked survivor")
	}
	if _, err := x.AddUsers(target); err == nil {
		t.Fatal("incremental update accepted incomplete roster")
	}
	if _, _, err := x.UpdateUsers(target); err != nil {
		t.Fatal(err)
	}
	if x.nativeUsersDirty || allowed(initial[0]) || allowed(duplicate) || !allowed(target[0]) || !allowed(target[1]) || !allowed(target[2]) {
		t.Fatal("authoritative repair did not restore target roster")
	}
}

func TestIncompleteRosterStopsUnisolatedInstance(t *testing.T) {
	for _, proto := range []string{"vless", "vmess"} {
		t.Run(proto, func(t *testing.T) {
			n := &model.NodeSpec{Protocol: proto, Network: "tcp", ListenIP: "127.0.0.1", ServerPort: reserveFreeTCPPort(t)}
			old := model.UserSpec{ID: 1, UUID: "11111111-1111-4111-8111-111111111111"}
			next := model.UserSpec{ID: 1, UUID: "33333333-3333-4333-8333-333333333333"}
			x := New(config.KernelConfig{Type: "xray", LogLevel: "error", ConfigDir: t.TempDir()})
			if err := x.Start(n, []model.UserSpec{old}, kernel.TLSCert{}); err != nil {
				t.Fatal(err)
			}
			defer x.Stop()
			target := []model.UserSpec{next}
			if proto == "vless" {
				a, err := toMemoryUser(proto, n, old)
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				local, remote := net.Pipe()
				defer local.Close()
				defer remote.Close()
				if !x.limitDispatcher.registerManagedSession(ctx, a, &retryCloseConn{Conn: local, fail: true}) {
					t.Fatal("failed to install test session")
				}
			} else {
				// This protocol lacks the per-credential dispatch gate. Fail the
				// second native installation after the first one has succeeded.
				target = append(target, next)
			}
			if _, _, err := x.UpdateUsers(target); !errors.Is(err, kernel.ErrRosterReconciliation) || x.IsRunning() {
				t.Fatal("unisolated instance continued serving after incomplete update")
			}
			if err := x.Start(n, []model.UserSpec{next}, kernel.TLSCert{}); err != nil || !x.IsRunning() {
				t.Fatalf("failed to restore clean instance: %v", err)
			}
		})
	}
}
