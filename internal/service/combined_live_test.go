package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/sagernet/sing-vmess/vless"
	M "github.com/sagernet/sing/common/metadata"
)

func TestRuleSourceFailurePreservesRestrictedLiveSession(t *testing.T) {
	var healthy atomic.Bool
	var fetches atomic.Int32
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		if !healthy.Load() {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"version":3,"rules":[{"domain":["blocked.example"]}]}`)
	}))
	defer mirror.Close()
	path := filepath.Join(t.TempDir(), "custom.json")
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	s, n, users := startRosterFixture(t, "singbox", "vless", path)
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
			go func() { defer c.Close(); io.Copy(c, c) }()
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
	ping := func(c net.Conn) bool {
		c.SetDeadline(time.Now().Add(time.Second))
		if _, err := c.Write([]byte("ab")); err != nil {
			return false
		}
		var b [2]byte
		_, err := io.ReadFull(c, b[:])
		return err == nil && string(b[:]) == "ab"
	}
	kept, removed := dial(users[0]), dial(users[1])
	if !ping(kept) || !ping(removed) {
		t.Fatal("initial connections")
	}
	def := map[string]any{"type": "remote", "tag": "required", "format": "source", "url": mirror.URL + "/rules.json"}
	data, err := json.Marshal(map[string]any{"route": map[string]any{"rule_set": []any{def}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	next := *n
	next.CustomRoutes = append(slices.Clone(n.CustomRoutes), map[string]any{"rule_set": "required", "outbound": "block"})
	limited := users[0]
	limited.SpeedLimit = 3
	added := model.UserSpec{ID: 44, UUID: "44444444-4444-4444-8444-444444444444"}
	target := []model.UserSpec{limited, added}
	push := func() {
		s.applyPullResult(context.Background(), pullResult{forced: true, config: &next, configHash: computeConfigHash(&next), users: target, userHash: computeUserHash(target), userMutSeq: s.userMutSeq, configMutSeq: s.configMutSeq})
	}
	for i := 0; i < 3; i++ {
		push()
		if !ping(kept) || len(s.appliedState.Users) != 1 || s.appliedState.Users[0].SpeedLimit != 3 || !s.configPending {
			t.Fatalf("failure %d: applied=%v pending=%v", i, s.appliedState.Users, s.configPending)
		}
	}
	if fetches.Load() < 3 || ping(removed) {
		t.Fatal("missing failed preparations or revocation")
	}
	healthy.Store(true)
	push()
	if s.configPending || len(s.appliedState.Users) != 2 || !ping(dial(added)) {
		t.Fatal("new grant not released after recovery")
	}
	current := dial(added)
	if !ping(current) {
		t.Fatal("recovery stream")
	}
	initialFetches := fetches.Load()
	// The poller elides the config body when its hash is unchanged.
	s.applyPullResult(context.Background(), pullResult{forced: true, configConfirmed: true, users: target, userHash: computeUserHash(target), userMutSeq: s.userMutSeq, configMutSeq: s.configMutSeq})
	if !ping(current) || fetches.Load() != initialFetches {
		t.Fatal("duplicate snapshot reloaded")
	}
}
