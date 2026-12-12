package config

import (
	"crypto/sha256"
	"fmt"
	"os"
)

// LocalFileSettings contains the effective settings needed by the installed
// kernel parser. Binding credentials are not part of its input.
type LocalFileSettings struct {
	Instance   string
	NodeID     int
	Cert       CertConfig
	Kernel     KernelConfig
	Standalone *StandaloneNodeConfig
	// SyntaxOnly means a machine has no known child kernel for this input.
	SyntaxOnly        bool
	UnknownWorkingDir bool
}

const BindingInventoryHeader = "X-Xboard-Binding-Inventory"

// MachineRuntime identifies the kernels selected for discovered children.
// Only IDs and kernel types are returned to a local binding preflight.
type MachineRuntime struct {
	DefaultKernel string
	Children      map[int]string
}

func (c *Config) MachineRuntimeKey() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d", c.InstanceID, c.Panel.URL, c.Machine.MachineID))))
}

func ReadRegularFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%q is not a regular file", path)
	}
	return os.ReadFile(path)
}
