package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestThreeStandaloneInstancesWithPanelBinding(t *testing.T) {
	dir := t.TempDir()
	cfg, env, meta := filepath.Join(dir, "config.yml"), filepath.Join(dir, "credentials.env"), filepath.Join(dir, "meta.json")
	data, err := os.ReadFile("../../examples/standalone.yml.example")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(cfg, data, 0600); err != nil {
		t.Fatal(err)
	}
	check := func(want []string) {
		t.Helper()
		result, err := loadInstallMeta(meta)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, row := range result.Instances {
			ids = append(ids, row.ID)
		}
		if !slices.Equal(ids, want) || result.LatestInstanceID != want[len(want)-1] {
			t.Fatalf("unexpected metadata IDs %v / %s", ids, result.LatestInstanceID)
		}
	}
	if err = runConfigMetadata([]string{"--config", cfg, "--meta", meta}); err != nil {
		t.Fatal(err)
	}
	want := []string{"ss-chacha20", "ss2022-aes128", "ss2022-aes256"}
	check(want)
	if err = runConfigInit([]string{"--config", cfg, "--output", cfg, "--credentials-in", env, "--credentials-out", env, "--meta", meta, "--mode", "node", "--panel-url", "https://panel.invalid", "--node-id", "5", "--token", "fixture"}); err != nil {
		t.Fatal(err)
	}
	check(append(want, "panel-invalid-node-5-da86d8"))
	root, err := loadDeployment(cfg, env, dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(root.Instances) != 4 || root.Instances[3].Panel.Token != "fixture" {
		t.Fatal("mixed configuration lost binding or credential")
	}
	raw, err := loadWritableRootConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	removed, err := removeMatchingBinding(raw, "", 0, 0, want[1])
	if err != nil {
		t.Fatal(err)
	}
	if err = saveBindingRemoval(cfg, env, meta, raw, removed, commitBindingFiles); err != nil {
		t.Fatal(err)
	}
	check([]string{want[0], want[2], "panel-invalid-node-5-da86d8"})
	root, err = loadDeployment(cfg, env, dir, cfg)
	if err != nil || len(root.Instances) != 3 || root.Instances[2].Panel.Token != "fixture" {
		t.Fatalf("removal lost configuration or credential: %v", err)
	}

}
