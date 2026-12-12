package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cedar2025/xboard-node/internal/config"
)

func TestReportIncludesExplicitEmptyDeviceSnapshot(t *testing.T) {
	received := make(chan map[string]json.RawMessage, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		received <- body
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":true}`))
	}))
	defer server.Close()
	client := NewClient(config.PanelConfig{URL: server.URL, NodeID: 1, Token: "local-test"})
	if err := client.Report(nil, map[int][]string{}, nil, 0, [2]uint64{}, [2]uint64{}, [2]uint64{}, nil); err != nil {
		t.Fatal(err)
	}
	body := <-received
	if string(body["alive"]) != "{}" {
		t.Fatalf("missing explicit empty snapshot: %s", body["alive"])
	}
	if err := client.Report(map[int][2]int64{23: {7, 11}}, nil, map[int]int{23: 2}, 0, [2]uint64{}, [2]uint64{}, [2]uint64{}, nil); err != nil {
		t.Fatal(err)
	}
	body = <-received
	if _, ok := body["alive"]; ok || string(body["traffic"]) != `{"23":[7,11]}` || string(body["online"]) != `{"23":2}` {
		t.Fatalf("unexpected report: %s / %s / %s", body["alive"], body["traffic"], body["online"])
	}
}

func TestDeviceReportWireFormats(t *testing.T) {
	var w WSClient
	q := make(chan wsMessage, 1)
	w.writeCh.Store(&q)
	w.SendMachineDeviceReport(7, nil)
	if len(q) != 0 {
		t.Fatal("sent devices while disconnected")
	}
	w.connected.Store(true)
	check := func(want string) {
		t.Helper()
		select {
		case msg := <-q:
			if msg.Event != WSEventReportDevices || string(msg.Data) != want {
				t.Fatalf("unexpected device message: %s %s", msg.Event, msg.Data)
			}
		default:
			t.Fatal("missing device report")
		}
	}
	devices := map[int][]string{123: {"192.0.2.1", "::1"}}
	w.SendDeviceReport(devices)
	w.SendMachineDeviceReport(7, nil) // a full queue must not replace the previous snapshot
	check(`{"123":["192.0.2.1","::1"]}`)
	w.SendMachineDeviceReport(7, devices)
	check(`{"devices":{"123":["192.0.2.1","::1"]},"node_id":7}`)
	w.SendMachineDeviceReport(0, nil)
	check(`{"devices":{},"node_id":0}`)
}
