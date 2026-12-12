package main

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// The foreground terminal can cancel xbctl while its service manager finishes
// the current command. A second interrupt must not kill the rollback child.
func bindingServiceCommand(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd.Run()
}

// A directory lock has no stale marker after an interrupted process exits.
func lockInstallDir(path string) (*os.File, error) {
	dir, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		dir.Close()
		return nil, fmt.Errorf("cannot lock installation directory: %w", err)
	}
	return dir, nil
}
