package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

// Older OpenRC services cannot report their next directory. Reuse the live
// cwd only if the standard service inputs predate this process. Check ctime
// as well: deployment tools can replace a script while preserving its mtime.
func legacyOpenRCDirectory(live string, pid int32) string {
	if pid <= 0 || live == "" {
		return ""
	}
	p, err := process.NewProcess(pid)
	if err != nil {
		return ""
	}
	start, err := p.CreateTime()
	if err != nil {
		return ""
	}
	out, err := exec.Command("rc-service", "--resolve", openRCService).Output()
	if err != nil {
		return ""
	}
	script := strings.TrimSpace(string(out))
	if !filepath.IsAbs(script) {
		return ""
	}
	paths := []string{script, defaultInstallRoot + "/openrc-launch.sh", "/etc/rc.conf", "/etc/conf.d"}
	for _, pattern := range []string{"/etc/conf.d/xboard-node*", "/etc/rc.conf.d", "/etc/rc.conf.d/*.conf"} {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			return ""
		}
		paths = append(paths, matches...)
	}
	for _, path := range paths {
		for _, stat := range []func(string) (os.FileInfo, error){os.Lstat, os.Stat} {
			info, err := stat(path)
			if err != nil {
				return ""
			}
			data, ok := info.Sys().(*syscall.Stat_t)
			if !ok || !info.ModTime().Before(time.UnixMilli(start)) ||
				!time.Unix(data.Ctim.Unix()).Before(time.UnixMilli(start)) {
				return ""
			}
		}
	}
	return live
}
