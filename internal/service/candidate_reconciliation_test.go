package service

import (
	"context"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"testing"

	"github.com/cedar2025/xboard-node/internal/controlplane"
	"github.com/cedar2025/xboard-node/internal/model"
)

func TestAuditCombinedPreparation(t *testing.T) {
	k := &fakeKernel{}
	s := newTestService(k)
	ctx := context.Background()
	a := model.UserSpec{ID: 1, UUID: "11111111-1111-4111-8111-111111111111"}
	b := model.UserSpec{ID: 2, UUID: "22222222-2222-4222-8222-222222222222"}
	initial := &model.NodeSpec{Protocol: "vless", ServerPort: 14431}
	next := *initial
	next.ServerPort++
	submit := func(n *model.NodeSpec, users []model.UserSpec) {
		s.applyPullResult(ctx, pullResult{forced: true, config: n, configHash: computeConfigHash(n), users: users, userHash: computeUserHash(users), userMutSeq: s.userMutSeq, configMutSeq: s.configMutSeq})
	}
	submit(initial, []model.UserSpec{a})
	k.reloadErr = kernel.ErrResourcePreparation
	for round := 1; round <= 3; round++ {
		prev := k.stopCalls
		submit(&next, []model.UserSpec{a, b})
		t.Logf("round=%d stops=%d starts=%d applied=%d running=%v", round, k.stopCalls-prev, k.startCalls, len(s.appliedState.Users), k.running)
		if k.stopCalls != prev || len(s.appliedState.Users) != 1 || !k.running {
			t.Fatal("observation differs")
		}
	}
}
func TestAuditWSRecoverySameConfig(t *testing.T) {
	k := &fakeKernel{}
	s := newTestService(k)
	nc := &model.NodeSpec{Protocol: "vless", ServerPort: 14439}
	s.lastConfig = nc
	s.lastConfigHash = computeConfigHash(nc)
	s.configPending = true
	src := &scriptedPollingSource{pollFn: func(int) (controlplane.Snapshot, error) { return controlplane.Snapshot{}, nil }}
	s.source = src
	s.wsResyncWanted.Store(5)
	s.handleWSEvent(context.Background(), controlplane.Event{Type: controlplane.EventSyncConfig, Config: nc})
	t.Logf("configPending=%v resync generation=%d", s.configPending, s.wsResyncWanted.Load())
	if !s.configPending || s.wsResyncWanted.Load() != 6 {
		t.Fatal("pending changed")
	}
}
