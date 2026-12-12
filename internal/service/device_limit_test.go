package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/controlplane"
	"github.com/cedar2025/xboard-node/internal/panel"
	"github.com/gorilla/websocket"
)

// Keep one source connected and issue individual attempts from a second IP.
func occupiedDevice(t *testing.T, kind string) (*Service, func()) {
	t.Helper()
	s, _, a, open := liveDeviceService(t, kind)
	c := open(a.UUID, "127.0.0.1")
	if c == nil {
		t.Fatal("first connection failed")
	}
	t.Cleanup(func() { c.Close() })
	return s, func() {
		t.Helper()
		if extra := open(a.UUID, "127.0.0.2"); extra != nil {
			extra.Close()
			t.Fatal("expected device refusal")
		}
	}
}

type wireLimits struct {
	Events *uint64 `json:"device_limit_events"`
	Speed  *int    `json:"speed_limited_users"`
}

func (l wireLimits) check(t *testing.T, want uint64) {
	t.Helper()
	if l.Events == nil || *l.Events != want || l.Speed == nil || *l.Speed != 1 {
		t.Fatalf("bad limits: %+v want %d rejections and one rate limit", l, want)
	}
}

type deviceReport struct {
	Machine int `json:"machine_id"`
	Node    int `json:"node_id"`
	Metrics struct{ Limits wireLimits }
	Traffic map[int][2]int64
	Alive   map[int][]string
}

func captureReports(t *testing.T, failFirst bool) (string, <-chan deviceReport) {
	t.Helper()
	var attempts atomic.Int32
	reports := make(chan deviceReport, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var report deviceReport
		if r.Method != "POST" || r.URL.Path != "/api/v2/server/report" || json.NewDecoder(r.Body).Decode(&report) != nil {
			t.Error("invalid report")
			w.WriteHeader(400)
			return
		}
		reports <- report
		if failFirst && attempts.Add(1) == 1 {
			w.WriteHeader(503)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL, reports
}

func sendDeviceReport(t *testing.T, s *Service, reports <-chan deviceReport, want uint64) deviceReport {
	t.Helper()
	s.startReport()
	select {
	case <-s.reportDone:
	case <-time.After(5 * time.Second):
		t.Fatal("HTTP timeout")
	}
	select {
	case r := <-reports:
		r.Metrics.Limits.check(t, want)
		t.Logf("HTTP machine=%d node=%d events=%d", r.Machine, r.Node, *r.Metrics.Limits.Events)
		return r
	default:
		t.Fatal("missing report")
		return deviceReport{}
	}
}

func TestDeviceLimitReporting(t *testing.T) {
	url, reports := captureReports(t, true)
	s, reject := occupiedDevice(t, "singbox")
	s.sink = controlplane.NewPanelControlPlane(config.PanelConfig{URL: url, NodeID: 7}, config.WSConfig{}, s.cfg.Kernel)
	reject()
	reject()
	s.tracker.Process(map[int][2]int64{1: {11, 17}}, map[int]map[string]bool{1: {"127.0.0.1": true}}, 1)
	for range 2 {
		r := sendDeviceReport(t, s, reports, 2)
		if r.Node != 7 || r.Traffic[1] != [2]int64{11, 17} || len(r.Alive[1]) != 1 || r.Alive[1][0] != "127.0.0.1" {
			t.Fatalf("report retry: %+v", r)
		}
	}
	// Each socket closes after one status, forcing the client to reconnect.
	frames := make(chan wireLimits, 4)
	ws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{}
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		c.SetReadDeadline(time.Now().Add(3 * time.Second))
		if c.WriteJSON(map[string]string{"event": "auth.success"}) != nil {
			return
		}
		var msg struct {
			Event string
			Data  struct{ Limits wireLimits }
		}
		if c.ReadJSON(&msg) == nil && msg.Event == "node.status" {
			frames <- msg.Data.Limits
		}
	}))
	defer ws.Close()
	ctx, cancel := context.WithCancel(t.Context())
	client := panel.NewWSClient("ws"+strings.TrimPrefix(ws.URL, "http"), "fixture", 7, panel.WSClientConfig{StatusInterval: 20 * time.Millisecond, BackoffInitial: 10 * time.Millisecond}, nil, nil, s.wsMetrics)
	done := make(chan struct{})
	go func() { defer close(done); client.Run(ctx) }()
	defer func() { cancel(); <-done }()
	for range 2 {
		select {
		case l := <-frames:
			l.check(t, 2)
			t.Logf("WS node.status events=%d", *l.Events)
		case <-time.After(5 * time.Second):
			t.Fatal("missing node.status")
		}
	}
	cancel()
	<-done
	reject()
	if r := sendDeviceReport(t, s, reports, 3); len(r.Traffic) != 0 {
		t.Fatal("duplicate traffic")
	}
	next := newService(s.cfg, controlplane.NewLocalControlPlane(s.cfg))
	s.userPolicy.NoteDeviceLimitRejection()
	if next.limiter.SnapshotMetrics().DeviceLimitEvents != 0 {
		t.Fatal("old callback reached new service")
	}
}

func TestDeviceLimitNodeIsolation(t *testing.T) {
	url, reports := captureReports(t, false)
	client := panel.NewClient(config.PanelConfig{URL: url, MachineID: 42})
	a, rejectA := occupiedDevice(t, "singbox")
	b, rejectB := occupiedDevice(t, "xray")
	a.sink = controlplane.NewMachinePanelControlPlane(client.ForNode(11), a.cfg.Kernel, nil, nil)
	b.sink = controlplane.NewMachinePanelControlPlane(client.ForNode(12), b.cfg.Kernel, nil, nil)
	rejectA()
	rejectB()
	rejectA()
	for i, s := range []*Service{a, b} {
		r := sendDeviceReport(t, s, reports, uint64(2-i))
		if r.Machine != 42 || r.Node != 11+i {
			t.Fatalf("wrong node %d/%d", r.Machine, r.Node)
		}
	}
	local, reject := occupiedDevice(t, "standalone")
	reject()
	local.pushReportSync(time.Second)
	if local.sink.SupportsReporting() || local.limiter.SnapshotMetrics().DeviceLimitEvents != 1 || local.reportDone != nil || len(reports) != 0 {
		t.Fatal("bad local accounting or unexpected report")
	}
}
