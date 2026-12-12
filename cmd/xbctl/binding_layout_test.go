package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBindingEditPreservesCertificateAndSetsProcessPort(t *testing.T) {
	dir := t.TempDir()
	cfg, env, meta := filepath.Join(dir, "config.yml"), filepath.Join(dir, "credentials.env"), filepath.Join(dir, "meta.json")
	const flat = "id: west\ncert: {cert_mode: ' SELF ', domain: fixture.test}\nstandalone: {enabled: true, node: {protocol: anytls, server_port: 2443}, users: [{id: 1, uuid: fixture}]}\nhealth_port: 25000\n"
	if err := os.WriteFile(cfg, []byte(flat), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--config", cfg, "--output", cfg, "--credentials-in", env, "--credentials-out", env, "--meta", meta, "--mode", "machine", "--panel-url", "https://fixture.invalid", "--machine-id", "7", "--token", "fixture"}
	for _, tc := range []struct {
		args []string
		port int
	}{{nil, 25000}, {[]string{"--health-port", "25001"}, 25001}, {[]string{"--health-port", "0"}, 0}, {nil, 0}, {[]string{"--health-port", "25002"}, 25002}} {
		if err := runConfigInit(append(args, tc.args...)); err != nil {
			t.Fatal(err)
		}
		root, err := loadDeployment(cfg, env, dir, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if len(root.Instances) != 2 || root.ProcessHealthPort() != tc.port || root.Cert.CertDir != "" || root.Instances[0].Cert.CertDir != filepath.Join(dir, "certs") {
			t.Fatalf("process port or certificate ownership changed: port %d cert %q top %q", root.ProcessHealthPort(), root.Instances[0].Cert.CertDir, root.Cert.CertDir)
		}
	}
}

func TestRemovalAcceptsOnlyWholePositiveID(t *testing.T) {
	for _, raw := range []string{"9,10", "9suffix", "9.5", "0", "-9", "999999999999999999999999999999999"} {
		if _, _, err := parseRemoveNodeArgs([]string{"--panel", "http://test", "--node-id", raw}); err == nil {
			t.Fatal(raw)
		}
		if _, _, err := parseRemoveMachineArgs([]string{"--panel", "http://test", "--machine-id", raw}); err == nil {
			t.Fatal(raw)
		}
	}
}

func TestRemovalArgumentAliases(t *testing.T) {
	for _, flag := range []string{"--panel", "-a", "--api"} {
		for _, tc := range []struct {
			parse  func([]string) (string, int, error)
			idFlag string
			valid  bool
		}{
			{parseRemoveNodeArgs, "--node-id", true},
			{parseRemoveNodeArgs, "-n", true},
			{parseRemoveNodeArgs, "--machine-id", false},
			{parseRemoveMachineArgs, "--machine-id", true},
			{parseRemoveMachineArgs, "--node-id", false},
			{parseRemoveMachineArgs, "-n", false},
		} {
			panel, id, err := tc.parse([]string{tc.idFlag, "7", flag, " https://p.invalid "})
			if (err == nil) != tc.valid || tc.valid && (panel != "https://p.invalid" || id != 7) {
				t.Fatalf("%s %s: got %q, %d, %v", tc.idFlag, flag, panel, id, err)
			}
		}
	}
}
