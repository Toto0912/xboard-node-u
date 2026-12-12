package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cedar2025/xboard-node/internal/config"
	procnet "github.com/shirou/gopsutil/v4/net"
)

// Use the installed manager's existing lock, including when its installer is
// invoked directly. The OpenRC upgrade wrapper delegates locking to the script.
func lockBindingDeployment(manager serviceManager) (func(), error) {
	if manager == openRC {
		const path = "/run/xboard-node-alpine-install.lock"
		if err := os.Mkdir(path, 0700); err != nil {
			return nil, fmt.Errorf("cannot lock deployment for binding: %w", err)
		}
		return func() { _ = os.Remove(path) }, nil
	}
	lock, err := lockInstallDir(filepath.Dir(defaultBinaryPath))
	if err != nil {
		return nil, err
	}
	return func() { _ = lock.Close() }, nil
}

func systemdWorkingDirectory() (string, error) {
	out, err := exec.Command("systemctl", "show", "--property=WorkingDirectory", "--value", serviceName).Output()
	if err != nil {
		return "", fmt.Errorf("read service working directory: %w", err)
	}
	if dir := strings.TrimSpace(string(out)); dir != "" {
		return dir, nil
	}
	return "/", nil
}

// An empty directory means a stopped OpenRC service has no observed cwd.
// Deployment validation can still check every absolute path.
func bindingServiceLocation(manager serviceManager, state string) (string, int32, error) {
	if state != "active" {
		if manager == systemd {
			dir, err := systemdWorkingDirectory()
			return dir, 0, err
		}
		return "", 0, nil
	}
	var pid string
	if manager == openRC {
		pid = supervisedNodePID("/proc", "/run/xboard-node.pid", defaultBinaryPath)
	} else {
		identity, err := serviceStartIdentity()
		if err != nil {
			return "", 0, err
		}
		pid, _, _ = strings.Cut(identity, ":")
	}
	id, err := strconv.ParseInt(pid, 10, 32)
	if err != nil || id <= 0 {
		return "", 0, errors.New("cannot identify the running node; retry once its state is stable")
	}
	dir, err := os.Readlink(filepath.Join("/proc", pid, "cwd"))
	if err != nil {
		return "", 0, fmt.Errorf("read running node working directory: %w", err)
	}
	return dir, int32(id), nil
}

// Validate a restart against the directory the manager will actually use. A
// changed service definition can disagree with the live process until restart.
func nextBindingDirectory(manager serviceManager, live string, pid int32) (string, error) {
	var dir string
	if manager == systemd {
		var err error
		dir, err = systemdWorkingDirectory()
		if err != nil {
			return "", err
		}
	} else {
		out, err := exec.Command("rc-service", openRCService, "xbctl_workdir").Output()
		if err != nil {
			// Legacy init scripts do not advertise the query. Only reuse an
			// observed directory while the service definition predates this PID.
			return legacyOpenRCDirectory(live, pid), nil
		}
		dir = strings.TrimSuffix(string(out), "\n")
	}
	if !filepath.IsAbs(dir) || strings.ContainsAny(dir, "\r\n") {
		return "", fmt.Errorf("invalid service working directory %q", dir)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("next service working directory: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("next service working directory %q is not a directory", dir)
	}
	return dir, nil
}

var errNodeUnhealthy = errors.New("managed node health check failed")

// Check the server end of this exact HTTP connection against the managed
// process's descriptors, so another program answering /healthz cannot pass.
func verifyNodeHealth(ctx context.Context, pid int32, port int) error {
	return checkNodeHealth(ctx, pid, port, nil)
}

func checkNodeHealth(ctx context.Context, pid int32, port int, inventory *map[string]config.MachineRuntime) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var clientAddr *net.TCPAddr
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		clientAddr, _ = info.Conn.LocalAddr().(*net.TCPAddr)
	}}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/healthz", port), nil)
	if err != nil {
		return err
	}
	if inventory != nil {
		req.Header.Set(config.BindingInventoryHeader, "1")
	}
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if clientAddr == nil {
		return errors.New("cannot identify local health connection")
	}
	conns, err := procnet.ConnectionsPidWithoutUidsWithContext(ctx, "tcp", pid)
	if err != nil {
		return err
	}
	for _, conn := range conns {
		if conn.Status == "ESTABLISHED" && conn.Laddr.Port == uint32(port) &&
			conn.Raddr.Port == uint32(clientAddr.Port) && net.ParseIP(conn.Laddr.IP).Equal(net.IPv4(127, 0, 0, 1)) &&
			net.ParseIP(conn.Raddr.IP).Equal(clientAddr.IP) {
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("%w: %s", errNodeUnhealthy, resp.Status)
			}
			if inventory != nil {
				var report struct {
					Machines map[string]config.MachineRuntime
				}
				// Older nodes answer the ordinary health response without inventory.
				if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&report); err == nil {
					*inventory = report.Machines
				}
			}
			return nil
		}
	}
	return errors.New("health response is not from the managed node")
}
