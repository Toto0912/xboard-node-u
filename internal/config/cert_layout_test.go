package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStaticLegacyCertDirectory(t *testing.T) {
	base := t.TempDir()
	parent := filepath.Join(base, "parent-certs")
	nodeKernel := filepath.Join(base, "override")
	cfg := Config{Kernel: KernelConfig{ConfigDir: base}, Cert: CertConfig{CertDir: parent}}
	tests := []struct {
		name   string
		entry  NodeEntry
		legacy string
	}{
		{"inherited custom", NodeEntry{NodeID: 1}, parent},
		{"kernel section inherited parent", NodeEntry{NodeID: 1, Kernel: &KernelOverride{}, Cert: &CertConfig{}}, filepath.Join(base, "certs")},
		{"previously isolated", NodeEntry{NodeID: 1, Cert: &CertConfig{}}, ""},
		{"kernel directory explicit", NodeEntry{NodeID: 1, Kernel: &KernelOverride{ConfigDir: nodeKernel}, Cert: &CertConfig{}}, ""},
		{"certificate directory explicit", NodeEntry{NodeID: 1, Cert: &CertConfig{CertDir: nodeKernel}}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg.Nodes = []NodeEntry{tc.entry}
			if got := cfg.ExpandNodes()[0].Cert.LegacyCertDir; got != tc.legacy {
				t.Fatalf("old directory = %q, want %q", got, tc.legacy)
			}
		})
	}
}

func TestStartupCertDirectoryUsesActualMachineLayout(t *testing.T) {
	base := t.TempDir()
	machine := &Config{InstanceID: "machine", Machine: &MachineConfig{MachineID: 1}, Kernel: KernelConfig{ConfigDir: base}}
	node := &Config{InstanceID: "static", Panel: PanelConfig{NodeID: 2}, Kernel: KernelConfig{ConfigDir: filepath.Join(base, "static")}}
	node.Cert.CertDir = machine.ExpandMachineNode(42, "").Cert.CertDir
	for _, order := range [][]*Config{{node, machine}, {machine, node}} {
		if err := ValidateStartupLayout(order); err == nil {
			t.Fatal("static and discovered node share a cert_dir")
		}
	}
	machine.Cert.CertDir = filepath.Join(base, "unused-base")
	node.Cert.CertDir = machine.Cert.CertDir
	if err := ValidateStartupLayout([]*Config{machine, node}); err != nil {
		t.Fatalf("unused machine base rejected: %v", err)
	}
	second := &Config{InstanceID: "other", Panel: PanelConfig{NodeID: 3}, Cert: CertConfig{CertDir: node.Cert.CertDir}}
	if err := ValidateStartupLayout([]*Config{node, second}); err == nil {
		t.Fatal("cross-instance static cert_dir collision accepted")
	}
}

func TestPhysicalDirectoryIsolation(t *testing.T) {
	base := t.TempDir()
	alias := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(base, alias); err != nil {
		t.Skip(err)
	}
	left := &Config{InstanceID: "first", Panel: PanelConfig{NodeID: 1}}
	right := &Config{InstanceID: "second", Panel: PanelConfig{NodeID: 2}}
	for _, paths := range [][2]string{{base, base}, {base, alias}, {filepath.Join(base, "future"), filepath.Join(alias, "future")}} {
		left.Kernel.ConfigDir = paths[0]
		right.Kernel.ConfigDir = paths[1]
		err := ValidateStartupLayout([]*Config{left, right})
		if err == nil || !strings.Contains(err.Error(), "first") || !strings.Contains(err.Error(), "second") {
			t.Fatalf("conflict %v: %v", paths, err)
		}
	}
	right.Kernel.ConfigDir = filepath.Join(alias, "different")
	if err := ValidateStartupLayout([]*Config{left, right}); err != nil {
		t.Fatal(err)
	}
	left.Nodes = []NodeEntry{{NodeID: 3, Kernel: &KernelOverride{ConfigDir: right.Kernel.ConfigDir}}}
	if err := ValidateStartupLayout([]*Config{left, right}); err == nil {
		t.Fatal("expanded node directory collision passed")
	}
}

func TestReservedMachineChildKernelDirectories(t *testing.T) {
	root := t.TempDir()
	alias := filepath.Join(t.TempDir(), "root")
	if err := os.Symlink(root, alias); err != nil {
		t.Skip(err)
	}
	machine := &Config{InstanceID: "machine", Panel: PanelConfig{URL: "https://test"}, Machine: &MachineConfig{MachineID: 1}, Kernel: KernelConfig{ConfigDir: root}}
	for _, phase := range []string{"future", "existing", "migrated"} {
		dirs := []string{filepath.Join(root, "node-11"), filepath.Join(alias, "node-11")}
		if phase == "migrated" {
			child := dirs[0]
			target := t.TempDir()
			second := filepath.Join(t.TempDir(), "alias")
			if err := os.Remove(child); err != nil {
				t.Fatal(err)
			}
			for _, link := range []string{child, second} {
				if err := os.Symlink(target, link); err != nil {
					t.Fatal(err)
				}
			}
			dirs = append(dirs, target, second)
		}
		if phase == "existing" {
			if err := os.Mkdir(filepath.Join(root, "node-11"), 0700); err != nil {
				t.Fatal(err)
			}
		}
		for _, child := range dirs {
			for _, other := range []*Config{
				{InstanceID: "cert-owner", Panel: PanelConfig{NodeID: 2}, Kernel: KernelConfig{ConfigDir: t.TempDir()}, Cert: CertConfig{CertDir: filepath.Join(child, "certs")}},
				{InstanceID: "static", Panel: PanelConfig{NodeID: 2}, Kernel: KernelConfig{ConfigDir: child}, Cert: CertConfig{CertDir: t.TempDir()}},
				{InstanceID: "group", Kernel: KernelConfig{ConfigDir: t.TempDir()}, Nodes: []NodeEntry{{NodeID: 3, Kernel: &KernelOverride{ConfigDir: child}}}},
				{InstanceID: "second", Panel: PanelConfig{URL: "https://test"}, Machine: &MachineConfig{MachineID: 2}, Kernel: KernelConfig{ConfigDir: child}},
			} {
				for _, order := range [][]*Config{{machine, other}, {other, machine}} {
					err := ValidateStartupLayout(order)
					if err == nil || !strings.Contains(err.Error(), other.InstanceID) || !strings.Contains(err.Error(), "machine") || !strings.Contains(err.Error(), "node-11") {
						t.Fatalf("%s: %v", other.InstanceID, err)
					}
				}
			}
		}
	}
	for _, name := range []string{"plain", "node-0", "node-01", "node-11-other"} {
		other := &Config{InstanceID: "ok", Panel: PanelConfig{NodeID: 2}, Kernel: KernelConfig{ConfigDir: filepath.Join(alias, name)}}
		if err := ValidateStartupLayout([]*Config{machine, other}); err != nil {
			t.Fatal(err)
		}
	}
}
