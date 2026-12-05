package service

import (
	"context"
	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	xk "github.com/cedar2025/xboard-node/internal/kernel/xray"
	"github.com/cedar2025/xboard-node/internal/model"
	"github.com/cedar2025/xboard-node/internal/porthopping"
	"net"
	"testing"
)

type auditKernelEvents struct {
	kernel.Kernel
	stops int
}

func (k *auditKernelEvents) ValidateRoster(n *model.NodeSpec, u []model.UserSpec) error {
	return k.Kernel.(*xk.Xray).ValidateRoster(n, u)
}
func (k *auditKernelEvents) Stop() { k.stops++; k.Kernel.Stop() }
func TestAuditActualRosterRetry(t *testing.T) {
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	s := newTestService(&fakeKernel{})
	s.cfg.Kernel = config.KernelConfig{Type: "xray", ConfigDir: t.TempDir(), LogLevel: "error"}
	k := &auditKernelEvents{Kernel: xk.New(s.cfg.Kernel)}
	s.kernel = k
	s.portHopping = porthopping.New(t.TempDir())
	defer k.Stop()
	a := []model.UserSpec{{ID: 1, UUID: "11111111-1111-4111-8111-111111111111"}}
	nc := &model.NodeSpec{Protocol: "vless", Network: "tcp", ListenIP: "127.0.0.1", ServerPort: port}
	ctx := context.Background()
	committed := 0
	sub := func(list []model.UserSpec) {
		s.applyPullResult(ctx, pullResult{commitUsers: func() { committed++ }, config: nc, configHash: computeConfigHash(nc), forced: true, users: list, userHash: computeUserHash(list), userMutSeq: s.userMutSeq, configMutSeq: s.configMutSeq})
	}
	sub(a)
	if !k.IsRunning() {
		t.Fatal("missing live Xray")
	}
	b := append(append([]model.UserSpec{}, a...), model.UserSpec{ID: 2, UUID: "synthetic-invalid-uuid-for-review-longer-than-36"})
	sub(b)
	for i := 1; i <= 3; i++ {
		prev := k.stops
		sub(b)
		t.Logf("unchanged invalid list repeat=%d service stop delta=%d kernel recovered=%v", i, k.stops-prev, k.IsRunning())
		if k.stops != prev || !k.IsRunning() {
			t.Fatal("real kernel observation differs")
		}
	}
	if committed != 1 || len(s.appliedState.Users) != 1 {
		t.Fatal("invalid roster committed")
	}
	b[1].UUID = "22222222-2222-4222-8222-222222222222"
	sub(b)
	if committed != 2 || len(s.appliedState.Users) != 2 || !k.IsRunning() {
		t.Fatal("corrected roster did not commit")
	}
}
