//go:build linux

package singbox

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	box "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/include"
	nativeRoute "github.com/sagernet/sing-box/route"
)

func mixedWatchCount(t *testing.T) (fds, watches int) {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		info, _ := os.Readlink("/proc/self/fd/" + name)
		if !strings.Contains(info, "inotify") {
			continue
		}
		fds++
		data, err := os.ReadFile("/proc/self/fdinfo/" + name)
		if err != nil {
			t.Fatal(err)
		}
		watches += strings.Count(string(data), "inotify wd:")
	}
	return
}

func mixedWatchStart(t *testing.T) (*box.Box, *nativeRoute.Router) {
	t.Helper()
	ctx := include.Context(context.Background())
	opts, err := parseOptions(ctx, M{"log": M{"level": "error"}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := box.New(box.Options{Context: ctx, Options: opts})
	if err != nil {
		t.Fatal(err)
	}
	if err = b.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b, b.Router().(*nativeRoute.Router)
}

func mixedWatchApply(t *testing.T, r *nativeRoute.Router, paths []string, refs []string) {
	t.Helper()
	var sets []M
	for i, p := range paths {
		sets = append(sets, M{"type": "local", "format": "source", "path": p, "tag": fmt.Sprintf("tag%d", i)})
	}
	opts, err := parseOptions(include.Context(context.Background()), M{"route": M{"rule_set": sets, "rules": []M{{"rule_set": refs, "action": "reject"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = r.ReplaceRouting(context.Background(), *opts.Route, nil, nil); err != nil {
		t.Fatal(err)
	}
}

func mixedWatchDir(t *testing.T, fail bool) string {
	t.Helper()
	d := t.TempDir()
	path := filepath.Join(d, "one.json")
	reviewWrite(t, path, "old.example")
	if fail {
		if os.Geteuid() == 0 {
			t.Skip("requires unprivileged directory access")
		}
		if err := os.Chmod(d, 0111); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(d, 0700) })
		if f, err := os.Open(d); err == nil {
			f.Close()
			t.Fatal("expected permission denial")
		}
	}
	return path
}

func TestLocalWatchMixedFailedGroups(t *testing.T) {
	a, b := mixedWatchDir(t, true), mixedWatchDir(t, true)
	_, r := mixedWatchStart(t)
	// One path is in use. Both files are readable but neither parent is watchable.
	for range 5 {
		mixedWatchApply(t, r, []string{a, b}, []string{"tag0"})
	}
	if err := os.WriteFile(a, []byte(warmBody("new.example")), 0600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{a, b} {
		if err := os.Chmod(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
	}
	set, _ := r.RuleSet("tag0")
	deadline := time.Now().Add(4 * time.Second)
	for !set.Match(&adapter.InboundContext{Domain: "new.example"}) {
		if time.Now().After(deadline) {
			t.Fatal("active file did not recover")
		}
		time.Sleep(5 * time.Millisecond)
	}
	fds, n := mixedWatchCount(t)
	t.Logf("both parents recovered: fds=%d watches=%d", fds, n)
	if n != 1 || fds != 1 {
		t.Fatalf("wanted only the referenced watch, got %d", n)
	}
}

func TestLocalWatchMixedHealthyGroups(t *testing.T) {
	for _, degraded := range []bool{false, true} {
		t.Run(fmt.Sprint("degraded=", degraded), func(t *testing.T) {
			a, b := mixedWatchDir(t, false), mixedWatchDir(t, false)
			paths := []string{a, b}
			if degraded {
				paths = append(paths, mixedWatchDir(t, true))
			}
			b0, n0 := mixedWatchCount(t)
			box, r := mixedWatchStart(t)
			for range 3 {
				mixedWatchApply(t, r, paths, []string{"tag0"})
			}
			fds, n := mixedWatchCount(t)
			t.Logf("one referenced healthy path, one unused healthy path, unused failed group=%v: fds=%d watches=%d", degraded, fds-b0, n-n0)
			if n-n0 != 1 || fds-b0 != 1 {
				t.Errorf("unused parent retained, total watches=%d", n-n0)
			}
			reviewWrite(t, a, "new.example")
			set, _ := r.RuleSet("tag0")
			until := time.Now().Add(2 * time.Second)
			for !set.Match(&adapter.InboundContext{Domain: "new.example"}) {
				if time.Now().After(until) {
					t.Fatal("retained watcher lost update")
				}
				time.Sleep(5 * time.Millisecond)
			}
			if err := box.Close(); err != nil {
				t.Fatal(err)
			}
			f2, n2 := mixedWatchCount(t)
			t.Logf("after close fds=%d watches=%d", f2-b0, n2-n0)
			if f2 != b0 || n2 != n0 {
				t.Fatal("residual resources after close")
			}
		})
	}
}
