package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/cedar2025/xboard-node/internal/config"
	"gopkg.in/yaml.v3"
)

type bindingFile struct {
	path string
	data []byte
	mode os.FileMode
}

func commitBindingFiles(files []bindingFile) error {
	return transactBindingFiles(files, nil, nil)
}

// Keep originals until both the file replacements and the requested activation succeed.
func transactBindingFiles(files []bindingFile, validate func(map[string]string) error, activate func() error) error {
	type change struct{ dst, staged, old string }
	var changes []change
	var temps []string
	defer func() {
		for _, name := range temps {
			_ = os.Remove(name)
		}
	}()
	stagedPaths := make(map[string]string)
	seen := make(map[string]bool)
	for _, f := range files {
		dst, err := filepath.Abs(f.path)
		if err != nil {
			return err
		}
		info, err := os.Lstat(dst)
		had := err == nil
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if had && info.Mode()&os.ModeSymlink != 0 {
			dst, err = filepath.EvalSymlinks(dst)
			if err != nil {
				return err
			}
			info, err = os.Stat(dst)
			if err != nil {
				return err
			}
		}
		if had && !info.Mode().IsRegular() {
			return fmt.Errorf("expected regular file: %s", dst)
		}
		if seen[dst] {
			return fmt.Errorf("duplicate binding output: %s", dst)
		}
		seen[dst] = true
		stage := func(data []byte, mode os.FileMode) (string, error) {
			tmp, err := os.CreateTemp(filepath.Dir(dst), ".xbctl-*")
			if err != nil {
				return "", err
			}
			temps = append(temps, tmp.Name())
			if err = tmp.Chmod(mode); err == nil {
				_, err = tmp.Write(data)
			}
			if err == nil {
				err = tmp.Sync()
			}
			return tmp.Name(), errors.Join(err, tmp.Close())
		}
		var old string
		if had {
			f.mode &= info.Mode().Perm()
			data, err := os.ReadFile(dst)
			if err != nil {
				return err
			}
			old, err = stage(data, info.Mode().Perm())
			if err != nil {
				return err
			}
		}
		staged, err := stage(f.data, f.mode)
		if err != nil {
			return err
		}
		changes = append(changes, change{dst, staged, old})
		stagedPaths[f.path] = staged
	}
	if validate != nil {
		if err := validate(stagedPaths); err != nil {
			return err
		}
	}
	rollback := func(count int, cause error) error {
		for i := count - 1; i >= 0; i-- {
			prev := changes[i]
			if prev.old == "" {
				cause = errors.Join(cause, os.Remove(prev.dst))
			} else {
				cause = errors.Join(cause, os.Rename(prev.old, prev.dst))
			}
		}
		return cause
	}
	for i, c := range changes {
		if err := os.Rename(c.staged, c.dst); err != nil {
			return rollback(i, err)
		}
	}
	if activate != nil {
		if err := activate(); err != nil {
			return rollback(len(changes), err)
		}
	}
	return nil
}

func bindingConfig(src string, root *config.RootConfig, update *config.Config) ([]byte, error) {
	doc := make(map[string]any)
	data, err := os.ReadFile(src)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if len(data) != 0 {
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return nil, err
		}
		if doc == nil {
			doc = make(map[string]any)
		}
	}
	original := make(map[string]map[string]any)
	record := func(raw map[string]any) error {
		b, err := yaml.Marshal(raw)
		if err != nil {
			return err
		}
		var inst config.Config
		if err := yaml.Unmarshal(b, &inst); err != nil {
			return err
		}
		id, err := inst.EffectiveInstanceID()
		if err != nil {
			return err
		}
		if _, ok := original[id]; ok {
			return fmt.Errorf("duplicate existing binding %s", id)
		}
		original[id] = raw
		return nil
	}
	if raw, ok := doc["instances"]; ok {
		items, ok := raw.([]any)
		if raw != nil && !ok {
			return nil, errors.New("instances must be a sequence")
		}
		for _, item := range items {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, errors.New("invalid instance")
			}
			if err := record(m); err != nil {
				return nil, err
			}
		}
	} else if root.Config.Panel.URL != "" || root.Config.IsStandalone() {
		old := make(map[string]any, len(doc))
		for k, v := range doc {
			old[k] = v
		}
		delete(old, "health_port")
		if err := record(old); err != nil {
			return nil, err
		}
		// These fields identify only the migrated binding. Shared settings stay at root.
		for _, k := range []string{"id", "panel", "machine", "nodes", "standalone"} {
			delete(doc, k)
		}
	}
	items := make([]map[string]any, 0)
	instances := normalizeRootInstances(root)
	for _, inst := range instances {
		id, err := inst.EffectiveInstanceID()
		if err != nil {
			return nil, err
		}
		oldID := id
		if len(inst.Nodes) > 0 && inst.InstanceID != "" && original[inst.InstanceID] != nil {
			oldID = inst.InstanceID
		}
		m := original[oldID]
		if m != nil && inst.IsStandalone() && (len(original) > 1) != (len(instances) > 1) {
			if err := preserveStandaloneCertDir(src, id, len(original), inst, root.Config.Cert, m); err != nil {
				return nil, err
			}
		}
		if m != nil && ((len(original) > 1) != (len(instances) > 1) || oldID != id) {
			k, _ := m["kernel"].(map[string]any)
			if path, _ := k["config_dir"].(string); path == "" {
				abs, err := filepath.Abs(src)
				if err != nil {
					return nil, err
				}
				if k == nil {
					k = map[string]any{}
					m["kernel"] = k
				}
				k["config_dir"] = config.DefaultInstanceDir(filepath.Dir(abs), oldID, len(original))
			}
		}
		if entries, ok := m["nodes"].([]any); ok && len(inst.Nodes) > 0 && len(entries) != len(inst.Nodes) {
			wanted := map[int]bool{}
			for _, n := range inst.Nodes {
				wanted[n.NodeID] = true
			}
			var left []any
			for _, entry := range entries {
				raw, _ := entry.(map[string]any)
				num, _ := raw["node_id"].(int)
				if wanted[num] {
					left = append(left, entry)
				}
			}
			m["nodes"] = left
			m["id"] = id
		}
		if m == nil || (update != nil && update.InstanceID == id) {
			fresh := m == nil
			if fresh {
				m = make(map[string]any)
				m["log"] = map[string]any{"level": "info", "output": "stdout"}
			}
			section := func(name string) map[string]any {
				v, _ := m[name].(map[string]any)
				if v == nil {
					v = make(map[string]any)
					m[name] = v
				}
				return v
			}
			m["id"] = id
			p := section("panel")
			p["url"] = inst.Panel.URL
			if inst.IsMachineMode() {
				v := section("machine")
				v["machine_id"] = inst.Machine.MachineID
				v["token_env"] = inst.Machine.TokenEnv
				delete(v, "token")
			} else {
				p["node_id"] = inst.Panel.NodeID
				if inst.Panel.NodeType != "" {
					p["node_type"] = inst.Panel.NodeType
				}
				p["token_env"] = inst.Panel.TokenEnv
				delete(p, "token")
			}
			k := section("kernel")
			if fresh {
				k["config_dir"] = inst.Kernel.ConfigDir
				k["log_level"] = inst.Kernel.LogLevel
			}
			if inst.Kernel.Type != "" {
				k["type"] = inst.Kernel.Type
			}
			if inst.Runtime.GoMemLimit != "" {
				section("runtime")["gomemlimit"] = inst.Runtime.GoMemLimit
			}
			if inst.Runtime.GoGCPercent != 0 {
				section("runtime")["gogc"] = inst.Runtime.GoGCPercent
			}
		}
		items = append(items, m)
	}
	doc["instances"] = items
	if root.HasTopHealthPort {
		doc["health_port"] = root.HealthPort
	}
	return yaml.Marshal(doc)
}

func preserveStandaloneCertDir(src, id string, oldCount int, inst config.Config, parent config.CertConfig, raw map[string]any) error {
	if inst.Kernel.ConfigDir != "" || inst.Cert.CertDir != "" {
		return nil
	}
	if inst.Cert.CertMode == "" {
		inst.Cert.CertMode = parent.CertMode
	}
	if inst.Cert.NormalizedMode() != "self" {
		return nil
	}
	path, err := filepath.Abs(src)
	if err != nil {
		return err
	}
	dir := config.DefaultInstanceDir(filepath.Dir(path), id, oldCount)
	originalCert, _ := raw["cert"].(map[string]any)
	cert := maps.Clone(originalCert)
	if cert == nil {
		cert = make(map[string]any)
	}
	cert["cert_dir"] = filepath.Join(dir, "certs")
	raw["cert"] = cert
	return nil
}

var envKeyPattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

func editCredentials(src string, set map[string]string, remove map[string]bool) ([]byte, error) {
	data, err := os.ReadFile(src)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	for k, v := range set {
		if !envKeyPattern.MatchString(k) || strings.ContainsAny(v, "\r\n\x00") {
			return nil, errors.New("invalid credential key or multiline value")
		}
	}
	seen := make(map[string]bool)
	var b strings.Builder
	for i, line := range strings.SplitAfter(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			b.WriteString(line)
			continue
		}
		k, _, ok := strings.Cut(trimmed, "=")
		if !ok || !envKeyPattern.MatchString(k) || seen[k] || strings.ContainsAny(strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r"), "\r\x00") {
			return nil, fmt.Errorf("invalid credentials at line %d", i+1)
		}
		seen[k] = true
		if v, ok := set[k]; ok {
			fmt.Fprintf(&b, "%s=%s\n", k, v)
		} else if !remove[k] {
			b.WriteString(line)
		}
	}
	for k, v := range set {
		if !seen[k] {
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteByte('\n')
			}
			fmt.Fprintf(&b, "%s=%s\n", k, v)
		}
	}
	return []byte(b.String()), nil
}

func saveBindingRemoval(cfg, creds, meta string, root *config.RootConfig, removed []config.Config, commit func([]bindingFile) error) error {
	files := []bindingFile{}
	y, err := bindingConfig(cfg, root, nil)
	if err != nil {
		return err
	}
	keys := map[string]bool{}
	mark := func(inst config.Config, remove bool) {
		keys[inst.Panel.TokenEnv] = remove
		if inst.Machine != nil {
			keys[inst.Machine.TokenEnv] = remove
		}
	}
	for _, inst := range removed {
		mark(inst, true)
	}
	for _, inst := range root.Instances {
		mark(inst, false)
	}
	markShared := root.Config
	// The legacy root can still contain the binding just removed. Only protect
	// inherited credentials while some instance actually consumes them.
	if len(root.Instances) > 0 {
		mark(markShared, false)
	}
	if _, err := os.Stat(creds); err == nil {
		data, err := editCredentials(creds, nil, keys)
		if err != nil {
			return err
		}
		files = append(files, bindingFile{creds, data, 0600})
	} else if !os.IsNotExist(err) {
		return err
	}
	version := ""
	prev, err := loadInstallMeta(meta)
	if err == nil {
		version = prev.Version
	} else if !os.IsNotExist(err) {
		return err
	}
	data, err := installMetaBytes(root, version, "")
	if err != nil {
		return err
	}
	// Publish the watched YAML after its credentials and metadata.
	return commit(append(files, bindingFile{meta, data, 0644}, bindingFile{cfg, y, 0600}))
}
