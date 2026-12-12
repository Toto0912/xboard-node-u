package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
)

// Apply live binding edits against the installed paths. A successful
// supervisor command alone does not establish that the node survived startup.
func applyLiveBinding(ctx context.Context, manager serviceManager, files []bindingFile) error {
	previous := serviceState()
	switch previous {
	case "active", "inactive", "failed":
	default:
		return fmt.Errorf("cannot update binding while service state is %s", previous)
	}
	oldPort := 0
	oldConfig, err := loadWritableRootConfig(defaultConfigPath)
	if err == nil {
		oldPort = oldConfig.ProcessHealthPort()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	var newPort int
	validate := func(staged map[string]string) error {
		credentials := staged[defaultCredentialsPath]
		if credentials == "" {
			credentials = defaultCredentialsPath
		}
		root, err := readDeployment(staged[defaultConfigPath], credentials, defaultConfigPath)
		if err != nil {
			return fmt.Errorf("candidate deployment: %w", err)
		}
		port := configuredDeploymentPort(root)
		newPort = port
		if port < 0 && previous == "inactive" {
			return validateDeploymentLayout(root, "")
		}
		workDir, pid, err := bindingServiceLocation(manager, previous)
		if err != nil {
			return err
		}
		restartDir, err := nextBindingDirectory(manager, workDir, pid)
		if err != nil {
			if port < 0 && previous == "failed" {
				return fmt.Errorf("%w; service state is failed: confirm it is inactive before removing the final binding without its working directory", err)
			}
			return err
		}
		var inventory map[string]config.MachineRuntime
		var old *config.RootConfig
		if previous == "active" {
			if oldPort > 0 {
				if err := checkNodeHealth(ctx, pid, oldPort, &inventory); err != nil {
					return fmt.Errorf("cannot verify the running node on configured health port %d; correct the YAML before binding: %w", oldPort, err)
				}
			}
			old, err = readDeployment(defaultConfigPath, defaultCredentialsPath, defaultConfigPath)
			if err != nil {
				return fmt.Errorf("cannot read current deployment: %w", err)
			}
		}
		if old != nil && inventory != nil {
			instances, err := old.NormalizeInstances()
			if err != nil {
				return err
			}
			ctxWait, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			for {
				var missing string
				for _, inst := range instances {
					if inst.IsMachineMode() && config.NeedsMachineRuntime(inst) {
						if _, ok := inventory[inst.MachineRuntimeKey()]; !ok {
							missing = inst.InstanceID
							break
						}
					}
				}
				if missing == "" {
					break
				}
				select {
				case <-ctxWait.Done():
					return fmt.Errorf("machine %s inventory incomplete; retry after discovery: %w", missing, ctxWait.Err())
				case <-time.After(150 * time.Millisecond):
				}
				inventory = nil
				if err := checkNodeHealth(ctxWait, pid, oldPort, &inventory); err != nil {
					return fmt.Errorf("machine %s inventory unavailable; retry after discovery: %w", missing, err)
				}
			}
		}
		if err := validateBindingDeployment(ctx, root, restartDir, inventory); err != nil {
			return fmt.Errorf("candidate deployment: %w", err)
		}
		if note := root.HealthPortNotice(); port >= 0 && note != "" {
			fmt.Fprintln(os.Stderr, note)
		}
		if old != nil {
			if err := validateBindingDeployment(ctx, old, restartDir, inventory); err != nil {
				return fmt.Errorf("cannot restore the current on-disk configuration; correct the YAML before binding: %w", err)
			}
			if err := checkMachineChanges(old, root, inventory); err != nil {
				return err
			}
		}
		if port <= 0 || (previous == "active" && port == oldPort) {
			return ctx.Err()
		}
		// Match the node's wildcard TCP listener, including when GODEBUG enables MPTCP.
		var lc net.ListenConfig
		lc.SetMultipathTCP(false)
		listener, err := lc.Listen(context.Background(), "tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			return fmt.Errorf("health port %d unavailable: %w", port, err)
		}
		return errors.Join(listener.Close(), ctx.Err())
	}

	identity := serviceStartIdentity
	if manager == openRC {
		identity = func() (string, error) {
			pid := supervisedNodePID("/proc", "/run/xboard-node.pid", defaultBinaryPath)
			if pid == "" {
				return "", errors.New("OpenRC node process is not running")
			}
			return pid, nil
		}
	}
	restart := func(ctx context.Context, port int) error {
		oldID, _ := identity() // A stopped service has no previous process.
		if err := dispatchService(manager, "restart", nil, bindingServiceCommand); err != nil {
			return fmt.Errorf("restart service: %w", err)
		}
		// The supervisor can acknowledge a restart before spawning its child.
		deadline := time.Now().Add(2 * time.Second)
		for {
			id, err := identity()
			if err == nil && id != oldID {
				break
			}
			if time.Now().After(deadline) {
				return errors.New("restart did not produce a new node process")
			}
			time.Sleep(100 * time.Millisecond)
		}
		return observeNodeStart(port, func() (string, error) {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			return identity()
		})
	}
	stop := func() error {
		if err := dispatchService(manager, "stop", nil, bindingServiceCommand); err != nil {
			return err
		}
		if serviceState() != "inactive" {
			return errors.New("node service did not stop")
		}
		return nil
	}
	attempted := false
	err = transactBindingFiles(files, validate, func() error {
		attempted = true
		if err := ctx.Err(); err != nil {
			return err
		}
		if newPort < 0 { // The last binding was removed.
			return errors.Join(stop(), ctx.Err())
		}
		return errors.Join(restart(ctx, newPort), ctx.Err())
	})
	if err == nil || !attempted {
		return err
	}
	// The transaction restored the original files. Restore the prior running
	// or stopped condition even when the failed attempt left a supervisor.
	var restoreErr error
	if previous == "active" {
		restoreErr = restart(context.WithoutCancel(ctx), oldPort)
	} else {
		restoreErr = stop()
	}
	if restoreErr != nil {
		return errors.Join(err, fmt.Errorf("restore previous service: %w", restoreErr))
	}
	return fmt.Errorf("previous deployment restored: %w", err)
}
