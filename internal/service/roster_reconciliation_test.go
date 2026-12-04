package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/controlplane"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/cedar2025/xboard-node/internal/panel"
	"github.com/sagernet/sing-vmess/vless"
	M "github.com/sagernet/sing/common/metadata"
)

// Inject one duplicate native installation after the real candidate installs.
// The service sees only the original, valid WS roster.
type duplicateNativeInstall struct {
	kernel.Kernel
	injected error
}

func (k *duplicateNativeInstall) UpdateUsers(users []model.UserSpec) (int, int, error) {
	if k.injected != nil {
		return k.Kernel.UpdateUsers(users)
	}
	target := append([]model.UserSpec(nil), users...)
	target = append(target, users[0])
	a, r, err := k.Kernel.UpdateUsers(target)
	k.injected = err
	return a, r, err
}

func TestPartialXrayWSRotationWaitsForFullREST(t *testing.T) {
	s, n, users := startRosterFixture(t, "xray", "vless")
	candidate, final := users[0], users[0]
	candidate.UUID = "33333333-3333-4333-8333-333333333333"
	final.UUID = "44444444-4444-4444-8444-444444444444"
	var updating atomic.Bool
	requested := make(chan string, 1)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/config") {
			if updating.Load() && r.Header.Get("If-None-Match") != "" {
				t.Error("forced config retained ETag")
			}
			w.Header().Set("ETag", "config")
			json.NewEncoder(w).Encode(panel.NodeConfig{Protocol: n.Protocol, Network: "tcp", ServerPort: n.ServerPort, ListenIP: n.ListenIP, CustomRoutes: n.CustomRoutes})
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/user") {
			http.NotFound(w, r)
			return
		}
		a := users[0]
		if updating.Load() {
			requested <- r.Header.Get("If-None-Match")
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			a = final
		}
		w.Header().Set("ETag", a.UUID)
		json.NewEncoder(w).Encode(panel.UsersResponse{Users: []panel.User{{ID: a.ID, UUID: a.UUID}, {ID: users[1].ID, UUID: users[1].UUID}}})
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.source = controlplane.NewPanelControlPlane(config.PanelConfig{URL: server.URL, NodeID: 1, Token: "fixture"}, config.WSConfig{}, s.cfg.Kernel)
	takeResult := func() pullResult {
		t.Helper()
		select {
		case res := <-s.pullResults:
			return res
		case <-time.After(4 * time.Second):
			t.Fatal("missing REST response")
			return pullResult{}
		}
	}
	s.pullViaAPIAsync(ctx)
	s.applyPullResult(ctx, takeResult()) // Prime both ETags and the wire config.
	echo, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) { defer c.Close(); io.Copy(c, c) }(c)
		}
	}()
	dial := func(u model.UserSpec) net.Conn {
		t.Helper()
		raw, err := net.DialTimeout("tcp4", net.JoinHostPort(n.ListenIP, strconv.Itoa(n.ServerPort)), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { raw.Close() })
		client, err := vless.NewClient(u.UUID, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		c, err := client.DialEarlyConn(raw, M.SocksaddrFromNet(echo.Addr()))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	probe := func(c net.Conn) error {
		c.SetDeadline(time.Now().Add(time.Second))
		if _, err := c.Write([]byte("x")); err != nil {
			return err
		}
		var b [1]byte
		if _, err := io.ReadFull(c, b[:]); err != nil {
			return err
		}
		if b[0] != 'x' {
			return errors.New("wrong echo")
		}
		return nil
	}
	closed := func(c net.Conn) bool {
		err := probe(c)
		var ne net.Error
		return err != nil && !(errors.As(err, &ne) && ne.Timeout())
	}
	old, survivor := dial(users[0]), dial(users[1])
	if probe(old) != nil || probe(survivor) != nil {
		t.Fatal("initial sessions unavailable")
	}
	fault := &duplicateNativeInstall{Kernel: s.kernel}
	s.kernel = fault
	updating.Store(true)
	ws := func(u model.UserSpec) {
		s.handleWSEvent(ctx, controlplane.Event{Type: controlplane.EventSyncUserDelta, DeltaAction: "add", DeltaUsers: []model.UserSpec{u}})
	}
	ws(candidate)
	if !errors.Is(fault.injected, kernel.ErrRosterReconciliation) || !s.usersNeedsReapply {
		t.Fatal("partial native installation did not enter pending state")
	}
	select {
	case tag := <-requested:
		if tag != "" {
			t.Fatal("forced roster retained ETag")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("missing unconditional full REST request")
	}
	if !closed(old) || !closed(dial(users[0])) || !closed(dial(candidate)) || probe(survivor) != nil {
		t.Fatal("wrong credentials or survivor interrupted while awaiting REST")
	}
	if computeUserHash(s.safeUsersForRestart()) != computeUserHash(users[1:]) {
		t.Fatal("unconfirmed grant in restart snapshot")
	}
	// A duplicate WS delta during the blocked poll invalidates that response.
	ws(candidate)
	close(release)
	stale := takeResult()
	stale.commitUsers = func() { t.Fatal("stale REST roster was confirmed") }
	s.applyPullResult(ctx, stale)
	if !s.usersNeedsReapply || probe(survivor) != nil || !closed(dial(candidate)) {
		t.Fatal("restrictions lost before fresh confirmation")
	}
	result := takeResult()
	if !result.forced || result.commitUsers == nil {
		t.Fatal("expected full authoritative response")
	}
	committed := false
	commit := result.commitUsers
	result.commitUsers = func() { commit(); committed = true }
	s.applyPullResult(ctx, result)
	if !committed || s.usersNeedsReapply || s.hasPendingForceResync() {
		t.Fatal("authoritative roster not confirmed")
	}
	if !closed(survivor) {
		t.Fatal("expected dirty instance replacement at REST recovery")
	}
	recovered, other := dial(final), dial(users[1])
	if probe(recovered) != nil || probe(other) != nil || !closed(old) || !closed(dial(users[0])) || !closed(dial(candidate)) {
		t.Fatal("incorrect roster after recovery")
	}
	ws(final)
	if probe(recovered) != nil || probe(other) != nil {
		t.Fatal("duplicate confirmation interrupted sessions")
	}
}

func TestWSIncompleteRosterSkipsLocalFallback(t *testing.T) {
	a := model.UserSpec{ID: 1, UUID: "a"}
	b := model.UserSpec{ID: 2, UUID: "b"}
	c := model.UserSpec{ID: 3, UUID: "c"}
	for _, test := range []struct {
		name    string
		event   controlplane.Event
		safe    []model.UserSpec
		updates int
	}{
		{"add", controlplane.Event{Type: controlplane.EventSyncUserDelta, DeltaAction: "add", DeltaUsers: []model.UserSpec{c}}, []model.UserSpec{a, b}, 0},
		{"remove", controlplane.Event{Type: controlplane.EventSyncUserDelta, DeltaAction: "remove", DeltaUsers: []model.UserSpec{a}}, []model.UserSpec{b}, 0},
		{"full", controlplane.Event{Type: controlplane.EventSyncUsers, Users: []model.UserSpec{b, c}}, []model.UserSpec{b}, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			k := &fakeKernel{running: true, addErr: kernel.ErrRosterReconciliation, removeErr: kernel.ErrRosterReconciliation, updateErr: kernel.ErrRosterReconciliation}
			s := newTestService(k)
			s.lastConfig = &model.NodeSpec{Protocol: "vless"}
			s.appliedState.Users = []model.UserSpec{a, b}
			s.updateUserState(s.appliedState.Users)
			s.handleWSEvent(context.Background(), test.event)
			if !s.usersNeedsReapply || !s.hasPendingForceResync() || k.startCalls != 0 || k.stopCalls != 0 || k.updateCalls != test.updates || computeUserHash(s.safeUsersForRestart()) != computeUserHash(test.safe) {
				t.Fatal("incomplete WS roster was retried locally or failed to preserve safe accounts")
			}
		})
	}
}
