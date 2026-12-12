package main

import (
	"github.com/cedar2025/xboard-node/internal/config"
	"runtime/debug"
	"testing"
)

func TestStrictMemoryUnits(t *testing.T) {
	for input, want := range map[string]int64{"512MB": 512000000, "512MiB": 512 << 20, "12": 12, "0B": 0, "1gb": 1000000000} {
		got, e := parseMemLimit(input)
		if e != nil || got != want {
			t.Fatalf("%s => %d, %v", input, got, e)
		}
	}
	for _, input := range []string{"123x", "-1MB", "9223372036854775807GB", ""} {
		if _, e := parseMemLimit(input); e == nil {
			t.Fatalf("accepted %s", input)
		}
	}
}

func TestRuntimeOverridesRestoreProcessDefaults(t *testing.T) {
	gc := debug.SetGCPercent(-1)
	debug.SetGCPercent(gc)
	limit := debug.SetMemoryLimit(-1)
	t.Cleanup(func() {
		applyRuntimeConfig(config.RuntimeConfig{})
		debug.SetGCPercent(gc)
		debug.SetMemoryLimit(limit)
	})
	for _, cfg := range []config.RuntimeConfig{{GoGCPercent: 65}, {GoMemLimit: "512MiB"}, {GoGCPercent: 65, GoMemLimit: "512MiB"}} {
		for i := 0; i < 2; i++ {
			applyRuntimeConfig(cfg)
			wantGC, wantLimit := gc, limit
			if cfg.GoGCPercent > 0 {
				wantGC = 65
			}
			if cfg.GoMemLimit != "" {
				wantLimit = 512 << 20
			}
			if got := debug.SetGCPercent(wantGC); got != wantGC {
				t.Fatalf("GC %d want %d", got, wantGC)
			}
			if got := debug.SetMemoryLimit(-1); got != wantLimit {
				t.Fatalf("memory %d want %d", got, wantLimit)
			}
			applyRuntimeConfig(config.RuntimeConfig{})
			if got := debug.SetGCPercent(gc); got != gc {
				t.Fatalf("GC baseline %d want %d", got, gc)
			}
			if got := debug.SetMemoryLimit(-1); got != limit {
				t.Fatalf("memory baseline %d want %d", got, limit)
			}
		}
	}
}
