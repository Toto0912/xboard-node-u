package machine

import (
	"encoding/json"
	"github.com/cedar2025/xboard-node/internal/panel"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAuditStaleSwitchAfterPending(t *testing.T) {
	f := newSwitchBoundaryNode(t, false, 3600)
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var count atomic.Int32
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	f.respond.Store(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := f.tcp
		if count.Add(1) == 1 {
			cfg.Network = "xhttp"
			close(entered)
			<-release
		}
		_ = json.NewEncoder(w).Encode(cfg)
	}))
	f.pushConfig("xhttp")
	go func() { defer close(done); f.rediscover(f.ctx) }()
	t.Cleanup(func() { free(); <-done })
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("probe not pending")
	}
	f.onWSEvent(panel.WSEvent{Type: panel.WSEventConfigPending, NodeID: 7})
	free()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("probing did not finish")
	}
	f.mu.Lock()
	replaced := f.nodes[7] != f.first
	f.mu.Unlock()
	t.Logf("new pending notice while old switch check in flight: original child replaced=%v", replaced)
	if replaced {
		t.Fatal("stale switch replaced the running child")
	}
}
