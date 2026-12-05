package singbox

import (
	"encoding/json"
	"fmt"
	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestRemotePreflightBoundAndStop(t *testing.T) {
	var active, peak atomic.Int32
	arrived := make(chan struct{}, 10)
	quit := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := active.Add(1)
		defer active.Add(-1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		arrived <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-quit:
		}
	}))
	defer server.Close()
	defer close(quit)
	p := filepath.Join(t.TempDir(), "router.json")
	write := func(m M) {
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(p, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(M{})
	sb := New(config.KernelConfig{ConfigDir: t.TempDir(), CustomConfig: p, LogLevel: "error"})
	n := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t)}
	if err := sb.Start(n, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	var sets []M
	for i := 0; i < 9; i++ {
		tag := fmt.Sprint("r", i)
		sets = append(sets, M{"type": "remote", "format": "source", "tag": tag, "url": server.URL + "/" + tag})
	}
	write(M{"route": M{"rule_set": sets}})
	done := make(chan error, 1)
	go func() { done <- sb.Reload(n, testUsers, kernel.TLSCert{}) }()
	for i := 0; i < 4; i++ {
		select {
		case <-arrived:
		case <-time.After(time.Second):
			t.Fatal("did not start four downloads")
		}
	}
	if !sb.IsRunning() {
		t.Fatal("live instance lost while preparing")
	}
	stopped := make(chan struct{})
	go func() { sb.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("stop waited on mirror")
	}
	if err := <-done; err == nil || peak.Load() != 4 || sb.IsRunning() {
		t.Fatalf("err=%v peak=%d running=%v", err, peak.Load(), sb.IsRunning())
	}
}
