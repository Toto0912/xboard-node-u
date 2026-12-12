package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCustomDNSPreservesGeneratedListenerChecks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dns.json")
	if err := os.WriteFile(path, []byte(`{"dns":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	first := Config{InstanceID: "one", Standalone: &StandaloneConfig{Enabled: true, Node: StandaloneNodeConfig{Protocol: "http", ServerPort: 8443}}}
	second := Config{InstanceID: "two", Kernel: KernelConfig{CustomConfig: path}, Standalone: &StandaloneConfig{Enabled: true, Node: StandaloneNodeConfig{Protocol: "http", ServerPort: 8443}}}
	if err := ValidateStartupLayout([]*Config{&first, &second}); err == nil {
		t.Fatal("custom DNS hid a TCP conflict")
	}
	if err := checkHealthListener(8443, &second); err == nil {
		t.Fatal("custom DNS hid the health listener")
	}
	second.Standalone.Node.Protocol = "tuic"
	if err := ValidateStartupLayout([]*Config{&first, &second}); err != nil {
		t.Fatal(err)
	}
	if err := checkHealthListener(8443, &second); err != nil {
		t.Fatal(err)
	}
}
