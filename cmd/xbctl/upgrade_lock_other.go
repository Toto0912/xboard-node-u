//go:build !linux

package main

import (
	"errors"
	"os"
)

func legacyOpenRCDirectory(string, int32) string { return "" }

func bindingServiceCommand(name string, args ...string) error {
	return runCommand(name, args...)
}

func lockInstallDir(string) (*os.File, error) {
	return nil, errors.New("automatic binary upgrades require Linux")
}
