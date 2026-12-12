// Package sources prepares the pinned upstream sources used for local builds.
package sources

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Git runs a Git command in dir and includes its output on failure.
func Git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

// Kernel describes an upstream release, the exact commit and its local patch.
type Kernel struct {
	Name, Repository, Tag, Revision, Patch string
}

// Prepare refuses unexpected revisions and does not overwrite local changes.
func (k Kernel) Prepare() error {
	patch, err := filepath.Abs(filepath.Join("patches", k.Patch))
	if err != nil {
		return err
	}
	if _, err := os.Stat(patch); err != nil {
		return err
	}
	dir := filepath.Join("third_party", k.Name)
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		if err := os.MkdirAll("third_party", 0755); err != nil {
			return err
		}
		if _, err := Git(".", "clone", "--depth", "1", "--branch", k.Tag, k.Repository, dir); err != nil {
			return err
		}
	}
	head, err := Git(dir, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if head != k.Revision {
		return fmt.Errorf("unexpected %s revision %s; expected %s (existing checkout left untouched)", k.Name, head, k.Revision)
	}
	if _, err := Git(dir, "apply", "--reverse", "--check", patch); err == nil {
		return nil
	}
	status, err := Git(dir, "status", "--porcelain")
	if err != nil {
		return err
	}
	if status != "" {
		return fmt.Errorf("%s checkout contains changes; refusing to overwrite them", k.Name)
	}
	if _, err := Git(dir, "apply", "--check", patch); err != nil {
		return err
	}
	_, err = Git(dir, "apply", patch)
	return err
}
