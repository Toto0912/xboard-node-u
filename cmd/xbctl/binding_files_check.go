package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"os/exec"

	"reflect"
	"strings"

	"github.com/cedar2025/xboard-node/internal/config"
)

// Use the installed node for native parsing, with the same build tags as the
// next service start. The helper reads local inputs and exits before startup.
func validateBindingDeployment(ctx context.Context, root *config.RootConfig, dir string, inventory map[string]config.MachineRuntime) error {
	if err := validateDeploymentRuntime(root, dir, inventory); err != nil {
		return err
	}
	instances, err := root.NormalizeInstances()
	if err != nil {
		return err
	}
	files, err := config.BuildLocalSettings(instances, dir, inventory)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}
	var input bytes.Buffer
	if err := json.NewEncoder(&input).Encode(files); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, defaultBinaryPath, "-check-local-files")
	cmd.Stdin = &input
	cmd.Dir = dir
	var diagnostic bytes.Buffer
	cmd.Stderr = &diagnostic
	if err := cmd.Run(); err != nil {
		if diagnostic.Len() != 0 {
			return errors.New(strings.TrimSpace(diagnostic.String()))
		}
		return fmt.Errorf("check local files with installed node: %w", err)
	}
	return nil
}

// An unrelated binding can proceed with shared checks on legacy or health-disabled
// services. Replacing a machine's dynamic inputs also needs evidence for rollback.
func checkMachineChanges(old, next *config.RootConfig, inventory map[string]config.MachineRuntime) error {
	before, err := old.NormalizeInstances()
	if err != nil {
		return err
	}
	after, err := next.NormalizeInstances()
	if err != nil {
		return err
	}
	byKey := make(map[string]*config.Config)
	for _, inst := range after {
		if inst.IsMachineMode() {
			byKey[inst.MachineRuntimeKey()] = inst
		}
	}
	for _, inst := range before {
		if !inst.IsMachineMode() {
			continue
		}
		key := inst.MachineRuntimeKey()
		replacement := byKey[key]
		dynamic := config.NeedsMachineRuntime(inst) || (replacement != nil && config.NeedsMachineRuntime(replacement))
		if !dynamic {
			continue
		}
		snapshot, known := inventory[key]
		if known && (replacement == nil || len(snapshot.Children) == 0 || replacement.Kernel.Type == snapshot.DefaultKernel || replacement.Kernel.Type == "xray") {
			continue
		}
		if replacement == nil || !reflect.DeepEqual(inst.Cert, replacement.Cert) || !reflect.DeepEqual(inst.Kernel, replacement.Kernel) {
			return fmt.Errorf("instance %s: cannot change machine file settings without verified child kernels and certificate cache locations", inst.InstanceID)
		}
	}
	return nil
}
