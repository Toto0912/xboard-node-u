package sources

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// CheckPackages runs with the same target and tags as the subsequent node
// build. An embedded module version alone cannot distinguish two checkouts.
func CheckPackages(tags, goos, arch string) error {
	if os.Getenv("GOWORK") != "off" || os.Getenv("GOFLAGS") != "-mod=readonly" {
		return fmt.Errorf("build requires GOWORK=off GOFLAGS=-mod=readonly")
	}
	cmd := exec.Command("go", "list", "-deps", "-tags", tags, "-f", `{{if .Module}}{{.Module.Path}}|{{.ImportPath}}|{{.Dir}}{{end}}`, "./cmd/xboard-node")
	if goos != "" || arch != "" {
		cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+arch, "CGO_ENABLED=0")
	}
	cmd.Stderr = os.Stderr
	output, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("resolve node packages: %w", err)
	}
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	deps := pins()
	counts := make(map[string]int)
	for _, line := range strings.Split(string(output), "\n") {
		if line == "" {
			continue
		}
		fields := strings.SplitN(line, "|", 3)
		if len(fields) != 3 {
			return fmt.Errorf("unexpected go list output %q", line)
		}
		mod, path, dir := fields[0], fields[1], fields[2]
		for _, p := range deps {
			if path != p.Module && !strings.HasPrefix(path, p.Module+"/") {
				continue
			}
			want := filepath.Join(root, "third_party", p.Name, filepath.FromSlash(strings.TrimPrefix(path, p.Module)))
			if mod != p.Module || filepath.Clean(dir) != want {
				return fmt.Errorf("%s: expected %s in %s, got %s in %s", path, p.Module, want, mod, dir)
			}
			counts[p.Name]++
		}
	}
	for _, p := range deps {
		if counts[p.Name] == 0 {
			return fmt.Errorf("no packages found for %s with tags %q", p.Module, tags)
		}
		fmt.Printf("%s: %d packages from %s\n", p.Name, counts[p.Name], filepath.Join(root, "third_party", p.Name))
	}
	return nil
}
