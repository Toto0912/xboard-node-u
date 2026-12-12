package xray

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/features/routing"
	"github.com/xtls/xray-core/transport"
)

type failingDeviceRoute struct{ routing.Dispatcher }

func (failingDeviceRoute) Dispatch(context.Context, net.Destination) (*transport.Link, error) {
	return nil, errors.New("downstream unavailable")
}

func TestDeviceLimitDispatch(t *testing.T) {
	const email = "user@1"
	tcp := net.TCPDestination(net.LocalHostIP, 80)
	udp := net.UDPDestination(net.LocalHostIP, 53)
	for _, tc := range []struct {
		name    string
		wantErr string
		events  int
	}{
		{"dispatch", "device limit exceeded", 1},
		{"link", "device limit exceeded", 1},
		{"udp", "device limit exceeded", 1},
		{"fallback", "device limit exceeded", 1},
		{"udp-free", "downstream", 0},
		{"ranked", "downstream", 0},
		{"same", "downstream", 0},
		{"unpublished", "not active", 0},
		{"revoked", "not active", 0},
		{"removed", "not active", 0},
		{"anonymous", "downstream", 0},
		{"no-source", "source IP required", 0},
		{"no-policy", "device limit exceeded", 0},
		{"nil-policy", "device limit exceeded", 0},
		{"nil-callback", "device limit exceeded", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestDispatcher()
			d.innerDisp = failingDeviceRoute{}
			d.managedTag = "in"
			d.UpdateLimits(map[string]int{email: 1}, map[string]int{email: 1}, nil)
			events := 0
			p := &kernel.UserPolicy{OnDeviceLimitRejected: func() { events++ }}
			if tc.name != "unpublished" {
				p.Publish([]model.UserSpec{{ID: 1, DeviceLimit: 1}})
			}
			d.userPolicy = new(atomic.Pointer[kernel.UserPolicy])
			dest := tcp
			si := &session.Inbound{Tag: "in", User: &protocol.MemoryUser{Email: email}, Source: net.TCPDestination(net.ParseAddress("127.0.0.3"), 1234)}
			switch tc.name {
			case "fallback":
				si.Tag = "custom"
			case "udp", "udp-free":
				dest = udp
			case "ranked":
				si.Source.Address = net.LocalHostIP
			case "same":
				si.Source.Address = net.ParseAddress("127.0.0.2")
			case "revoked":
				p.Publish(nil)
			case "removed":
				d.accounts = map[string]protocol.Account{}
			case "anonymous":
				si.User = nil
			case "no-source":
				si.Source = net.Destination{}
			case "no-policy":
				d.userPolicy = nil
			case "nil-policy":
				p = nil
			case "nil-callback":
				p.OnDeviceLimitRejected = nil
			}
			if d.userPolicy != nil {
				d.userPolicy.Store(p)
			}
			if tc.name != "udp-free" {
				d.activeIPs[email] = map[string]int{"127.0.0.2": 1}
			}
			ctx := session.ContextWithInbound(t.Context(), si)
			var err error
			if tc.name == "link" {
				err = d.DispatchLink(ctx, dest, &transport.Link{})
			} else {
				_, err = d.Dispatch(ctx, dest)
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || events != tc.events {
				t.Fatalf("err=%v events=%d", err, events)
			}
			ips := d.activeIPs[email]
			if tc.name == "udp-free" {
				if len(ips) != 0 {
					t.Fatal("UDP reserved a TCP slot")
				}
			} else if len(ips) != 1 || ips["127.0.0.2"] != 1 {
				t.Fatalf("leaked admission: %v", ips)
			}
		})
	}
}
