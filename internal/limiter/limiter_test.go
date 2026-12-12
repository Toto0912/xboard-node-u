package limiter

import (
	"slices"
	"sync"
	"testing"

	"github.com/cedar2025/xboard-node/internal/model"
)

func TestDeviceLimitEvents(t *testing.T) {
	l := New()
	check := func(want uint64) {
		t.Helper()
		if got := l.SnapshotMetrics().DeviceLimitEvents; got != want {
			t.Fatalf("events = %d, want %d", got, want)
		}
	}
	check(0)
	l.RecordDeviceLimitRejection()
	check(1)
	l.RecordDeviceLimitRejection()
	check(2)
	check(2)
	l.UpdateUsers([]model.UserSpec{{ID: 1, UUID: "u", DeviceLimit: 1}})
	check(2)
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			for range 100 {
				l.RecordDeviceLimitRejection()
			}
		})
	}
	wg.Wait()
	check(3202)
	if New().SnapshotMetrics().DeviceLimitEvents != 0 {
		t.Fatal("counter shared between services")
	}
}

func TestNew(t *testing.T) {
	l := New()
	if l == nil {
		t.Fatal("New returned nil")
	}
}

func TestUpdateUsers(t *testing.T) {
	a := model.UserSpec{ID: 1, UUID: "a", DeviceLimit: 1, SpeedLimit: 8}
	b := model.UserSpec{ID: 2, UUID: "b", DeviceLimit: 2, SpeedLimit: 2}
	c := model.UserSpec{ID: 3, UUID: "c", DeviceLimit: 3, SpeedLimit: 3}
	l := New()
	st := NewSpeedTracker(l)
	for _, tc := range []struct {
		name  string
		users []model.UserSpec
	}{
		{"first", []model.UserSpec{a}},
		{"add", []model.UserSpec{a, b, c}},
		{"remove one", []model.UserSpec{a, c}},
		{"replace all", []model.UserSpec{b}},
		{"restore", []model.UserSpec{a, b, c}},
		{"remove multiple", []model.UserSpec{c}},
		{"empty", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l.UpdateUsers(tc.users)
			st.UpdateBuckets()
			if st.LimitedUserCount() != len(tc.users) || st.HasLimits() != (len(tc.users) != 0) {
				t.Fatalf("wrong active count: %d", st.LimitedUserCount())
			}
			for _, u := range []model.UserSpec{a, b, c} {
				want := slices.Contains(tc.users, u)
				limit, ok := l.GetDeviceLimitByUUID(u.UUID)
				if ok != want || (ok && limit != u.DeviceLimit) || (st.GetLimiter(u.UUID) != nil) != want {
					t.Errorf("stale device or speed limit for %q, present=%v", u.UUID, want)
				}
			}
		})
	}
}

func TestGetDeviceLimitByUUID(t *testing.T) {
	l := New()
	l.UpdateUsers([]model.UserSpec{
		{ID: 1, UUID: "u1", DeviceLimit: 3},
		{ID: 2, UUID: "u2", DeviceLimit: 0},
	})

	// User with device limit
	limit, ok := l.GetDeviceLimitByUUID("u1")
	if !ok || limit != 3 {
		t.Errorf("expected (3, true), got (%d, %v)", limit, ok)
	}

	// User without device limit
	_, ok = l.GetDeviceLimitByUUID("u2")
	if ok {
		t.Error("expected (_, false) for user with no device limit")
	}

	// Unknown UUID
	_, ok = l.GetDeviceLimitByUUID("unknown")
	if ok {
		t.Error("expected (_, false) for unknown UUID")
	}
}

func TestSnapshotMetrics(t *testing.T) {
	l := New()
	m := l.SnapshotMetrics()
	if m.DeviceLimitEvents != 0 {
		t.Errorf("expected 0 events initially, got %d", m.DeviceLimitEvents)
	}
}
