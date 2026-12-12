//go:build linux

package singbox

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	box "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/include"
	nativeRoute "github.com/sagernet/sing-box/route"
)

func TestLocalWatchRetirement(t *testing.T) {
	count := func() int {
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, e := range entries {
			target, _ := os.Readlink("/proc/self/fd/" + e.Name())
			if strings.Contains(target, "inotify") {
				n++
			}
		}
		return n
	}
	before := count()
	dir := t.TempDir()
	path := filepath.Join(dir, "set.json")
	reviewWrite(t, path, "blocked.example")
	route := M{"rule_set": []M{{"type": "local", "tag": "set", "format": "source", "path": path}}, "rules": []M{{"action": "reject", "rule_set": "set"}}}
	create := func() *box.Box {
		ctx := include.Context(context.Background())
		opts, err := parseOptions(ctx, M{"route": route, "log": M{"disabled": true}})
		if err != nil {
			t.Fatal(err)
		}
		b, err := box.New(box.Options{Context: ctx, Options: opts})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for range 5 {
		probe := create()
		if err := probe.PreStart(); err != nil {
			t.Fatal(err)
		}
		if count() != before {
			t.Fatal("PreStart registered a watcher")
		}
		if err := probe.Close(); err != nil {
			t.Fatal(err)
		}
	}
	b := create()
	if err := b.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	router := b.Router().(*nativeRoute.Router)
	for i := range 50 {
		route["rules"] = []M{{"action": "reject", "rule_set": "set"}, {"domain": fmt.Sprintf("edit%d.example", i), "action": "reject"}}
		opts, err := parseOptions(include.Context(context.Background()), M{"route": route})
		if err != nil {
			t.Fatal(err)
		}
		if err := router.ReplaceRouting(context.Background(), *opts.Route, nil, nil); err != nil {
			t.Fatal(err)
		}
		if got := count(); got != before+1 {
			t.Fatalf("cycle %d watchers=%d before=%d", i, got, before)
		}
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if got := count(); got != before {
		t.Fatalf("watchers leaked: %d -> %d", before, got)
	}
	t.Logf("inotify descriptors before=%d during=%d after=%d", before, before+1, count())
}
