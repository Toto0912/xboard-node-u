package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/cedar2025/xboard-node/internal/config"
)

// deploymentPort is negative only for an explicit empty binding list.
// Read the installer's literal KEY=value credential format without invoking a shell.
func deploymentPort(path, credentials, workingDir, installedPath string) (int, error) {
	root, err := loadDeployment(path, credentials, workingDir, installedPath)
	if err != nil {
		return 0, err
	}
	port := configuredDeploymentPort(root)
	if port >= 0 {
		if note := root.HealthPortNotice(); note != "" {
			fmt.Fprintln(os.Stderr, note)
		}
	}
	return port, nil
}

func configuredDeploymentPort(root *config.RootConfig) int {
	if root.Instances != nil && len(root.Instances) == 0 {
		return -1
	}
	return root.ProcessHealthPort()
}

func loadDeployment(path, credentials, workingDir, installedPath string) (*config.RootConfig, error) {
	root, err := readDeployment(path, credentials, installedPath)
	if err == nil {
		err = validateDeploymentLayout(root, workingDir)
	}
	return root, err
}

func readDeployment(path, credentials, installedPath string) (*config.RootConfig, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(credentials)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || !envKeyPattern.MatchString(key) {
			return nil, fmt.Errorf("invalid credentials entry on line %d", i+1)
		}
		old, existed := os.LookupEnv(key)
		if err := os.Setenv(key, value); err != nil {
			return nil, fmt.Errorf("invalid credentials entry on line %d", i+1)
		}
		defer func() {
			if existed {
				_ = os.Setenv(key, old)
			} else {
				_ = os.Unsetenv(key)
			}
		}()
	}
	return config.LoadRootFrom(path, installedPath)
}

func validateDeploymentLayout(root *config.RootConfig, workingDir string) error {
	return validateDeploymentRuntime(root, workingDir, nil)
}

func validateDeploymentRuntime(root *config.RootConfig, workingDir string, inventory map[string]config.MachineRuntime) error {
	instances, err := root.NormalizeInstances()
	if err != nil {
		return err
	}
	if workingDir == "" {
		for _, inst := range instances {
			for _, node := range inst.ExpandNodes() {
				for _, path := range []string{inst.Kernel.ConfigDir, inst.Kernel.CustomConfig, node.Kernel.ConfigDir, node.Kernel.CustomConfig, node.Cert.CertDir} {
					if path != "" && !filepath.IsAbs(path) {
						return fmt.Errorf("cannot verify the service working directory; use an absolute path for %q or confirm the service definition and restart first", path)
					}
				}
			}
		}
	}
	return config.ValidateRuntimeLayoutAt(instances, workingDir, inventory)
}

func runConfigHealthPort(args []string) error {
	fs := flag.NewFlagSet("health-port", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	path := fs.String("config", defaultConfigPath, "configuration file")
	env := fs.String("credentials", "", "service credentials file")
	workDir := fs.String("working-dir", "", "service working directory")
	installed := fs.String("installed-config", "", "final configuration pathname")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected health-port arguments")
	}
	if *env == "" {
		*env = filepath.Join(filepath.Dir(*path), "credentials.env")
	}
	if *installed == "" {
		*installed = *path
	}
	if *workDir == "" {
		*workDir = filepath.Dir(*installed)
	}
	port, err := deploymentPort(*path, *env, *workDir, *installed)
	if err != nil {
		return err
	}
	if port < 0 {
		fmt.Println("empty")
	} else {
		fmt.Println(port)
	}
	return nil
}
