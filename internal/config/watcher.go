package config

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cedar2025/xboard-node/internal/nlog"
	"github.com/fsnotify/fsnotify"
)

// Watcher reloads the config file on change (debounced) and calls onChange.
type Watcher struct {
	path     string
	debounce time.Duration
	onChange func(*RootConfig)
	watcher  *fsnotify.Watcher

	stopOnce sync.Once
	stopCh   chan struct{}
	stopped  atomic.Bool
}

// WatchConfigRoot reloads the root config after atomic replacements or in-place edits.
// Cancel ctx or call Stop to stop watching.
func WatchConfigRoot(ctx context.Context, path string, onChange func(*RootConfig)) (*Watcher, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}

	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}

	dir := filepath.Dir(absPath)
	if err := fsw.Add(dir); err != nil {
		fsw.Close()
		return nil, err
	}

	w := &Watcher{
		path:     absPath,
		debounce: 1 * time.Second,
		onChange: onChange,
		watcher:  fsw,
		stopCh:   make(chan struct{}),
	}

	go w.loop(ctx)
	nlog.Core().Info("config watcher started", "path", absPath)
	return w, nil
}

func (w *Watcher) loop(ctx context.Context) {
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
		w.watcher.Close()
	}()

	var ticks <-chan time.Time
	paths := map[string]bool{}
	dirs := map[string]bool{filepath.Dir(w.path): true}
	refresh := func() {
		paths = configWatchPaths(w.path)
		needed := map[string]bool{filepath.Dir(w.path): true}
		for path := range paths {
			needed[filepath.Dir(path)] = true
		}
		for dir := range needed {
			if !dirs[dir] {
				if err := w.watcher.Add(dir); err == nil {
					dirs[dir] = true
				} else {
					nlog.Core().Warn("watch config directory", "path", dir, "error", err)
				}
			}
		}
		for dir := range dirs {
			if !needed[dir] {
				_ = w.watcher.Remove(dir)
				delete(dirs, dir)
			}
		}
	}
	refresh()
	// Shared-host filesystems may update directory contents without emitting
	// inotify events. Stat the one config path; parse it only on a change.
	last, _ := os.Stat(w.path)
	poll := time.NewTicker(2 * time.Second)
	defer poll.Stop()
	schedule := func() {
		if timer == nil {
			timer = time.NewTimer(w.debounce)
		} else {
			timer.Reset(w.debounce)
		}
		ticks = timer.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.stopCh:
			return

		case <-poll.C:
			info, err := os.Stat(w.path)
			if err == nil && (last == nil || !os.SameFile(last, info) || last.ModTime() != info.ModTime() || last.Size() != info.Size()) {
				last = info
				if ticks == nil {
					schedule()
				}
			}
		case <-ticks:
			last, _ = os.Stat(w.path)
			ticks = nil
			refresh()
			w.reload()
		case ev, ok := <-w.watcher.Events:
			if !ok {
				return
			}
			if !paths[filepath.Clean(ev.Name)] {
				continue
			}
			if ev.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename|fsnotify.Remove) == 0 {
				continue
			}

			schedule()

		case err, ok := <-w.watcher.Errors:
			if !ok {
				return
			}
			nlog.Core().Warn("config watcher error", "error", err)
		}
	}
}

func (w *Watcher) reload() {
	if w.stopped.Load() {
		return
	}
	if _, err := os.Stat(w.path); err != nil {
		nlog.Core().Warn("keeping current config", "error", err)
		return
	}
	root, err := LoadRoot(w.path)
	if err != nil {
		nlog.Core().Error("config reload failed, keeping current config", "error", err)
		return
	}
	nlog.Core().Info("config reloaded successfully")
	w.onChange(root)
}

func (w *Watcher) Stop() {
	w.stopped.Store(true)
	w.stopOnce.Do(func() { close(w.stopCh) })
}

// Expand symlinks one component at a time so each replaceable link and the
// final filename has its own parent directory subscription.
func configWatchPaths(path string) map[string]bool {
	paths := map[string]bool{path: true}
	for depth := 0; depth < 255; depth++ {
		volume := filepath.VolumeName(path)
		parts := strings.FieldsFunc(strings.TrimPrefix(path, volume), func(r rune) bool { return r == filepath.Separator })
		current := volume + string(filepath.Separator)
		changed := false
		for i, part := range parts {
			current = filepath.Join(current, part)
			info, err := os.Lstat(current)
			if err != nil {
				paths[current] = true
				return paths
			}
			if info.Mode()&os.ModeSymlink == 0 {
				continue
			}
			paths[current] = true
			dest, err := os.Readlink(current)
			if err != nil {
				return paths
			}
			if !filepath.IsAbs(dest) {
				dest = filepath.Join(filepath.Dir(current), dest)
			}
			path = filepath.Join(append([]string{dest}, parts[i+1:]...)...)
			changed = true
			break
		}
		if !changed {
			paths[path] = true
			break
		}
	}
	return paths
}
