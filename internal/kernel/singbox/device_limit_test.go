package singbox

import (
	"testing"
	"time"

	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/sagernet/sing/common/bufio"
)

func TestDeviceLimitRoutedSessions(t *testing.T) {
	tr := NewConnTracker(0)
	tr.setUserMaps(map[string]int{"u": 1}, nil, "in")
	events := 0
	p := &kernel.UserPolicy{OnDeviceLimitRejected: func() { events++ }}
	tr.userPolicy.Store(p)
	md := testInboundContext("u", "127.0.0.2")
	md.Inbound = "in"
	tcp := func(wantClosed bool) {
		t.Helper()
		c := &testConn{}
		tracked := tr.RoutedConnection(t.Context(), c, md, nil, nil)
		if c.closed != wantClosed {
			t.Fatalf("closed=%v want=%v", c.closed, wantClosed)
		}
		tracked.Close()
		tracked.Close()
	}
	tcp(true) // unpublished
	p.Publish([]model.UserSpec{{ID: 1, UUID: "other", DeviceLimit: 1}})
	tcp(true)
	p.Publish([]model.UserSpec{{ID: 1, UUID: "u", DeviceLimit: 1}})
	first := testInboundContext("u", "127.0.0.1")
	first.Inbound = "in"
	c := tr.RoutedConnection(t.Context(), &testConn{}, first, nil, nil)
	defer c.Close()
	if events != 0 {
		t.Fatal("authorization failure counted")
	}
	tcp(true)
	if events != 1 {
		t.Fatal("TCP refusal must count once")
	}
	udp := udpLoopback(t)
	packet := tr.RoutedPacketConnection(t.Context(), bufio.NewPacketConn(udp), md, nil, nil)
	if udp.SetDeadline(time.Now()) == nil || events != 2 {
		t.Fatalf("UDP not rejected exactly once: %d", events)
	}
	packet.Close()
	packet.Close()
	p.Publish(nil)
	tcp(true)
	_, ips, n := tr.GetUserTraffic()
	if events != 2 || n != 1 || len(ips[1]) != 1 || !ips[1]["127.0.0.1"] {
		t.Fatalf("events=%d connections=%d IPs=%v", events, n, ips)
	}
	p.Publish([]model.UserSpec{{ID: 1, UUID: "u"}})
	tcp(false)
	if events != 2 {
		t.Fatal("unlimited connection counted")
	}
}

func TestDeviceLimitGlobalSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name, ip string
		reject   bool
	}{
		{"merged", "127.0.0.3", true}, {"known", "127.0.0.2", false}, {"ranked", "127.0.0.0", false}, {"expired", "127.0.0.3", false}, {"cleared", "127.0.0.3", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := NewConnTracker(0)
			tr.SetUserMap(map[string]int{"u": 1})
			tr.SetDeviceLimitFunc(func(string) (int, bool) { return 2, true })
			events := 0
			tr.userPolicy.Store(&kernel.UserPolicy{OnDeviceLimitRejected: func() { events++ }})
			hold := tr.RoutedConnection(t.Context(), &testConn{}, testInboundContext("u", "127.0.0.1"), nil, nil)
			defer hold.Close()
			tr.UpdateGlobalDevices(map[int][]string{1: {"127.0.0.2"}})
			switch tc.name {
			case "expired":
				tr.globalLastUpdate = time.Now().Add(-61 * time.Second)
			case "cleared":
				tr.ClearGlobalDevices()
			}
			c := &testConn{}
			defer tr.RoutedConnection(t.Context(), c, testInboundContext("u", tc.ip), nil, nil).Close()
			if c.closed != tc.reject || events != map[bool]int{true: 1, false: 0}[tc.reject] {
				t.Fatalf("closed=%v events=%d", c.closed, events)
			}
		})
	}
}
