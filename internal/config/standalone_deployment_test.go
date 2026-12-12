package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProcessHealthPortAndStandaloneIdentity(t *testing.T) {
	const instance = "  - id: west\n    standalone: {enabled: true, node: {protocol: http, server_port: 9080}, users: [{id: 1, uuid: fixture}]}\n"
	for _, tc := range []struct {
		name, top, first, second string
		want                     int
		notice                   bool
	}{
		{"explicit", "health_port: 9083\n", "", "", 9083, false},
		{"disabled", "health_port: 0\n", "    health_port: 9084\n", "", 0, true},
		{"legacy", "", "    health_port: 9084\n", "", 9084, false},
		{"later only", "", "", "    health_port: 9084\n", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MACHINE_ID", "7")
			t.Setenv("MACHINE_TOKEN", "unused")
			path := filepath.Join(t.TempDir(), "cfg.yml")
			east := strings.NewReplacer("west", "east", "9080", "9081").Replace(instance)
			if err := os.WriteFile(path, []byte(tc.top+"instances:\n"+instance+tc.first+east+tc.second), 0600); err != nil {
				t.Fatal(err)
			}
			root, err := LoadRoot(path)
			if err != nil {
				t.Fatal(err)
			}
			if root.ProcessHealthPort() != tc.want || (root.HealthPortNotice() != "") != tc.notice {
				t.Fatalf("port=%d notice=%q", root.ProcessHealthPort(), root.HealthPortNotice())
			}
			for _, inst := range root.Instances {
				if !inst.IsStandalone() || inst.IsMachineMode() || inst.InstanceID != inst.ConfiguredID {
					t.Fatal("inconsistent standalone identity")
				}
			}
		})
	}
}

func TestKnownStandaloneSocketConflicts(t *testing.T) {
	makeInstance := func(id, host, proto string) *Config {
		return &Config{InstanceID: id, Standalone: &StandaloneConfig{Enabled: true, Node: StandaloneNodeConfig{ListenIP: host, ServerPort: 9080, Protocol: proto}}}
	}
	for _, tc := range []struct {
		hostA, hostB, protoA, protoB string
		conflict                     bool
	}{
		{"127.0.0.1", "127.0.0.1", "shadowsocks", "shadowsocks", true},
		{"0.0.0.0", "127.0.0.1", "anytls", "http", true},
		{"::", "::1", "tuic", "hysteria2", true},
		{"127.0.0.1", "127.0.0.2", "shadowsocks", "shadowsocks", false},
		{"127.0.0.1", "127.0.0.1", "anytls", "tuic", false},
	} {
		err := ValidateStartupLayout([]*Config{makeInstance("west", tc.hostA, tc.protoA), makeInstance("east", tc.hostB, tc.protoB)})
		if (err != nil) != tc.conflict || err != nil && !(strings.Contains(err.Error(), "west") && strings.Contains(err.Error(), "east")) {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

func TestStandaloneHealthPortCannotShadowProxy(t *testing.T) {
	cfg := Config{ConfiguredID: "demo", Standalone: &StandaloneConfig{Enabled: true, Node: StandaloneNodeConfig{Protocol: "http", ServerPort: 9000}}}
	if err := checkHealthListener(9000, &cfg); err == nil || !strings.Contains(err.Error(), "demo") {
		t.Fatalf("expected process listener conflict: %v", err)
	}
	cfg.Standalone.Node.Protocol = "tuic"
	if err := checkHealthListener(9000, &cfg); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyStandaloneCertificateOwnership(t *testing.T) {
	parent := t.TempDir()
	standalone := Config{ConfiguredID: "west", Standalone: &StandaloneConfig{Enabled: true}, Cert: CertConfig{CertMode: "self"}}
	oldID, err := standalone.AutoInstanceID()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                     string
		anotherStandalone        bool
		configDir, certDir, want string
	}{
		{"unique old mixed", false, "", "", filepath.Join(parent, oldID, "certs")},
		{"explicit data", false, "pinned", "", ""},
		{"explicit cert", false, "", "pinned", ""},
		{"new multiple", true, "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			west := standalone
			west.Kernel.ConfigDir = tc.configDir
			west.Cert.CertDir = tc.certDir
			other := Config{Panel: PanelConfig{URL: "https://panel.example", NodeID: 1}}
			if tc.anotherStandalone {
				other = standalone
				other.ConfiguredID = "east"
			}
			root := RootConfig{Instances: []Config{west, other}}
			if err := root.assignInstanceIDs(); err != nil {
				t.Fatal(err)
			}
			root.setDefaultsFrom(parent)
			if got := root.Instances[0].Cert.LegacyCertDir; got != tc.want {
				t.Fatalf("legacy path %q, want %q", got, tc.want)
			}
			if root.Instances[0].Cert.CertDir == root.Instances[1].Cert.CertDir {
				t.Fatal("instances share certificate directory")
			}
		})
	}
}
