package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func BuildLocalSettings(instances []*Config, dir string, inventory map[string]MachineRuntime) ([]LocalFileSettings, error) {
	var files []LocalFileSettings
	for _, instance := range instances {
		nodes := instance.ExpandNodes()
		runtime, known := MachineRuntime{}, false
		if instance.IsMachineMode() {
			runtime, known = inventory[instance.MachineRuntimeKey()]
			if known && len(runtime.Children) > 0 {
				nodes = nil
				for id, kind := range runtime.Children {
					node := instance.ExpandMachineNode(id, "")
					if node.Kernel.Type == runtime.DefaultKernel {
						node.Kernel.Type = kind
					} else if node.Kernel.Type != "xray" {
						// Changing away from an explicit Xray default requires
						// transport information which the inventory doesn't contain.
						node.Kernel.Type = ""
					}
					nodes = append(nodes, node)
				}
			}
		}
		for _, node := range nodes {
			check := LocalFileSettings{Instance: instance.InstanceID, NodeID: node.Panel.NodeID, Kernel: node.Kernel, UnknownWorkingDir: dir == ""}
			if node.IsStandalone() {
				check.Standalone = &node.Standalone.Node
			}
			mode := node.Cert.EffectiveMode()
			if instance.IsMachineMode() {
				rootOnly := node == instance
				if rootOnly && mode == "content" && (node.Cert.CertContent == "" || node.Cert.KeyContent == "") {
					// A machine has no certificate cache of its own.
					mode = ""
				}
				check.SyntaxOnly = (rootOnly && (known || node.Kernel.Type != "xray")) || node.Kernel.Type == ""
				if !known && rootOnly && NeedsMachineRuntime(instance) {
					fmt.Fprintf(os.Stderr, "instance %s: child inventory unavailable; checking shared local inputs only\n", instance.InstanceID)
				}
			}
			// Pass only effective local inputs. DNS providers validate presence,
			// never the secret values, in this read-only preflight.
			check.Cert = CertConfig{CertMode: mode}
			switch mode {
			case "http", "dns":
				check.Cert.Domain = node.Cert.Domain
				if mode == "dns" {
					check.Cert.DNSProvider = node.Cert.DNSProvider
					check.Cert.DNSEnv = map[string]string{}
					for k, v := range node.Cert.DNSEnv {
						if strings.TrimSpace(v) != "" {
							check.Cert.DNSEnv[k] = "present"
						}
					}
				}
			case "file", "content":
				check.Cert = node.Cert
				check.Cert.DNSEnv = nil
				if mode == "file" && dir == "" && (!filepath.IsAbs(check.Cert.CertFile) || !filepath.IsAbs(check.Cert.KeyFile)) {
					return nil, fmt.Errorf("cannot resolve cert_file %q and key_file %q without a service working directory", check.Cert.CertFile, check.Cert.KeyFile)
				}
			case "none", "self", "":
				if !node.Kernel.HasCustomSettings() && check.Standalone == nil {
					continue
				}
			}
			files = append(files, check)
		}
	}
	return files, nil
}
func (k KernelConfig) HasCustomSettings() bool {
	return k.CustomConfig != "" || len(k.CustomOutbound) > 0 || len(k.CustomRoute) > 0
}

func NeedsMachineRuntime(machine *Config) bool {
	c := machine.Cert
	return (c.EffectiveMode() == "content" && (c.CertContent == "" || c.KeyContent == "")) ||
		(machine.Kernel.HasCustomSettings() && machine.Kernel.Type != "xray")
}
