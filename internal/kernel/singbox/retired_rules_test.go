package singbox

import (
	"runtime"
	"testing"
	"time"
	"weak"

	nativeRoute "github.com/sagernet/sing-box/route"
	nativeRule "github.com/sagernet/sing-box/route/rule"
)

type previousPolicyRefs struct {
	set    weak.Pointer[nativeRule.RemoteRuleSet]
	router weak.Pointer[nativeRoute.Router]
}

//go:noinline
func currentRefs(f *warmFixture) previousPolicyRefs {
	r := f.box.box.Router().(*nativeRoute.Router)
	s, ok := r.RuleSet("primary")
	if !ok {
		f.t.Fatal("primary missing")
	}
	return previousPolicyRefs{weak.Make(s.(*nativeRule.RemoteRuleSet)), weak.Make(r)}
}

//go:noinline
func policyWasCollected(ref previousPolicyRefs) (bool, bool) {
	return ref.set.Value() == nil, ref.router.Value() == nil
}

func drainGC(ref previousPolicyRefs, duration time.Duration) (bool, bool) {
	until := time.Now().Add(duration)
	for {
		runtime.GC()
		runtime.Gosched()
		setGone, routerGone := policyWasCollected(ref)
		if (setGone && routerGone) || time.Now().After(until) {
			return setGone, routerGone
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestRetiredRemoteRulesCollectedAfter304(t *testing.T) {
	f := newWarmFixture(t)
	f.confirm(warmBody("updated.example"), "v1", "updated.example")
	previous := currentRefs(f)
	dns := M{"servers": []M{{"type": "udp", "tag": "resolver", "server": "127.0.0.1"}}}
	f.config("new-local.example", nil, dns)
	if err := f.reload(f.node); err != nil {
		t.Fatal(err)
	}
	current := currentRefs(f)
	if current.router == previous.router || current.set == previous.set {
		t.Fatal("expected complete policy replacement")
	}
	f.check("new-local.example", "updated.example", "initial.example")
	after304 := f.request()
	for i := 0; i < 3; i++ {
		if after304.condition != "v1" {
			t.Fatal("missing conditional ETag")
		}
		after304.reply <- warmReply{status: 304}
		after304 = f.request()
	}
	f.check("new-local.example", "updated.example", "initial.example")
	goneSet, goneRouter := drainGC(previous, 2*time.Second)
	t.Logf("after full handoff and three completed HTTP 304 responses: retired ruleset collected=%t; retired router collected=%t", goneSet, goneRouter)
	after304.reply <- warmReply{200, "v2", warmBody("different.example")}
	f.waitFor("different.example")
	// Synchronize with publication of the new body and its source hash.
	u := f.box.box.Router().(*nativeRoute.Router).CurrentRuleSetUpdater()
	u.Pause()
	u.Start()
	afterSet, afterRouter := drainGC(previous, time.Second)
	t.Logf("after next HTTP 200 on the same live node: retired ruleset collected=%t; retired router collected=%t", afterSet, afterRouter)
	f.check("new-local.example", "different.example", "updated.example")
	if !afterSet || !afterRouter {
		t.Error("HTTP 200 control did not release both prior objects")
	}
	if !goneSet || !goneRouter {
		t.Error("retired objects are still reachable after the successful handoff")
	}
	runtime.KeepAlive(f)
}
