//go:build linux

package singbox

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	nativeRoute "github.com/sagernet/sing-box/route"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/model"
)

func TestLocalWatchNodeMixedRecovery(t *testing.T) {
	d := t.TempDir()
	custom := filepath.Join(d, "custom.json")
	rcSave(t, custom, M{"route": M{}})
	node := &model.NodeSpec{Protocol: "socks", ListenIP: "127.0.0.1", ServerPort: freeTestPort(t)}
	origin := ruleEchoProxy(t, node)
	s := New(config.KernelConfig{ConfigDir: d, CustomConfig: custom, LogLevel: "error"})
	if err := s.Start(node, testUsers, kernel.TLSCert{}); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	before := s.box
	r := s.box.Router().(*nativeRoute.Router)
	live, unused := mixedWatchDir(t, true), mixedWatchDir(t, true)
	for i := range 5 {
		active := fmt.Sprintf("active%d", i)
		sets := []M{{"type": "local", "format": "source", "tag": active, "path": live}, {"type": "local", "format": "source", "tag": "spare", "path": unused}}
		rcSave(t, custom, M{"route": M{"rule_set": sets, "rules": []M{{"rule_set": active, "action": "reject"}}}})
		old := r.CurrentRuleSetUpdater()
		if err := s.Reload(node, testUsers, kernel.TLSCert{}); err != nil {
			t.Fatal(err)
		}
		if s.box != before || r.CurrentRuleSetUpdater() == old {
			t.Fatal("expected new policy in same box")
		}
		if _, ok := r.RuleSet("spare"); !ok {
			t.Fatal("unused set missing")
		}
	}
	ruleProbe(t, node, origin, "old.example", false)
	ruleProbe(t, node, origin, "new.example", true)
	if err := os.WriteFile(live, []byte(warmBody("new.example")), 0600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{live, unused} {
		if err := os.Chmod(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if !reviewWait(s, "active4", "new.example", 4*time.Second) {
		t.Fatal("did not recover")
	}
	ruleProbe(t, node, origin, "old.example", true)
	ruleProbe(t, node, origin, "new.example", false)
	reviewWrite(t, live, "old.example")
	if !reviewWait(s, "active4", "old.example", 2*time.Second) {
		t.Fatal("missed next change")
	}
	ruleProbe(t, node, origin, "old.example", false)
	ruleProbe(t, node, origin, "new.example", true)
	_, w := mixedWatchCount(t)
	t.Logf("node reloaded in place 5 times; automatic reload and next edit verified by SOCKS5. inotify watches=%d", w)
	if w != 1 {
		t.Fatal("spare watch active")
	}
}
