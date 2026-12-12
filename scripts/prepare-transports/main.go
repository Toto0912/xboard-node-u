// Prepare the pinned transport dependencies used by the sing-box user-update patch.
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/cedar2025/xboard-node/scripts/internal/sources"
)

type dependency struct{ name, commit, patch, previouslyPatchedFile string }

func prepare(dep dependency) error {
	patch, err := filepath.Abs(filepath.Join("patches", dep.patch))
	if err != nil {
		return err
	}
	if _, err := os.Stat(patch); err != nil {
		return err
	}
	dir := filepath.Join("third_party", dep.name)
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
		if _, err := sources.Git(dir, "init", "--quiet"); err != nil {
			return err
		}
		if _, err := sources.Git(dir, "remote", "add", "origin", "https://github.com/SagerNet/"+dep.name+".git"); err != nil {
			return err
		}
		if _, err := sources.Git(dir, "fetch", "--depth", "1", "origin", dep.commit); err != nil {
			return err
		}
		if _, err := sources.Git(dir, "checkout", "--detach", "FETCH_HEAD"); err != nil {
			return err
		}
	}
	head, err := sources.Git(dir, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if head != dep.commit {
		return fmt.Errorf("unexpected %s revision %s; expected %s (checkout left untouched)", dep.name, head, dep.commit)
	}
	if _, err := sources.Git(dir, "apply", "--reverse", "--check", patch); err == nil {
		return nil
	}
	args := []string{"apply"}
	statusArgs := []string{"status", "--porcelain"}
	// Older checkouts may already carry the first part of the patch.
	if file := dep.previouslyPatchedFile; file != "" {
		if _, err := sources.Git(dir, "apply", "--reverse", "--check", "--include="+file, patch); err == nil {
			args = append(args, "--exclude="+file)
			statusArgs = append(statusArgs, "--", ".", ":(exclude)"+file)
		}
	}
	status, err := sources.Git(dir, statusArgs...)
	if err != nil {
		return err
	}
	if status != "" {
		return fmt.Errorf("%s contains changes; refusing to overwrite them", dep.name)
	}
	_, err = sources.Git(dir, append(args, patch)...)
	return err
}

func main() {
	for _, k := range sources.Transports {
		previous := map[string]string{"sing-vmess": "service.go", "sing-quic": "tuic/service.go"}
		dep := dependency{k.Name, k.Revision, k.Patch, previous[k.Name]}
		if err := prepare(dep); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(dep.name + " pinned source + user-update concurrency patch ready")
	}
}
