package sources

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
)

var SingBox = Kernel{Name: "sing-box", Repository: "https://github.com/SagerNet/sing-box.git", Tag: "v1.14.9", Revision: "45705f2fd5aaece9b64ee55802b5ec04e658c6a0", Patch: "sing-box-1.14.9.patch"}
var Xray = Kernel{Name: "xray-core", Repository: "https://github.com/XTLS/Xray-core.git", Tag: "v26.11.9", Revision: "676eaf66f8f05d4d558ee7a74b4736623d3feeb9", Patch: "xray-core-26.11.9.patch"}
var Transports = []Kernel{
	{Name: "sing-vmess", Revision: "f97239c0f17eb5f86b032be7631c423fd543227b", Patch: "sing-vmess-user-snapshot.patch"},
	{Name: "sing-quic", Revision: "a512d1004402f29e00a07249077335253adf1445", Patch: "sing-quic-tuic-users.patch"},
}

type pin struct {
	Kernel
	Module, Version string
}

func pins() []pin {
	return []pin{
		{SingBox, "github.com/sagernet/sing-box", SingBox.Tag},
		{Xray, "github.com/xtls/xray-core", "v1.260327.1-0.20261109052709-676eaf66f8f0"},
		{Transports[0], "github.com/sagernet/sing-vmess", "v0.2.9-0.20261130040717-f97239c0f17e"},
		{Transports[1], "github.com/sagernet/sing-quic", "v0.7.2-0.20261207120018-a512d1004402"},
	}
}

type entry struct {
	pin
	PatchSHA256, TreeSHA256 string
}

const manifest = "scripts/internal/sources/prepared.json"

func fileHash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// WalkDir visits siblings in lexical order. Hash exact bytes from LF
// checkouts. Quoted paths and targets preserve record boundaries.
func treeHash(root string) (string, error) {
	h := sha256.New()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			if !d.IsDir() {
				return fmt.Errorf("expected directory %s", root)
			}
			return nil
		}
		name, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		if name == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case d.IsDir():
			fmt.Fprintf(h, "dir %q\n", name)
		case d.Type().IsRegular():
			sum, err := fileHash(path)
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "file %q %s\n", name, sum)
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "link %q %q\n", name, target)
		default:
			return fmt.Errorf("unsupported entry %q", path)
		}
		return nil
	})
	return fmt.Sprintf("%x", h.Sum(nil)), err
}

func checkModule() error {
	data, err := exec.Command("go", "mod", "edit", "-json").Output()
	if err != nil {
		return fmt.Errorf("read go.mod: %w", err)
	}
	type module struct{ Path, Version string }
	var mod struct {
		Require []module
		Replace []struct{ Old, New module }
	}
	if err = json.Unmarshal(data, &mod); err != nil {
		return err
	}
	for _, p := range pins() {
		var version, replacement string
		for _, m := range mod.Require {
			if m.Path == p.Module {
				version = m.Version
			}
		}
		for _, r := range mod.Replace {
			if r.Old.Path == p.Module {
				if r.Old.Version != "" || r.New.Version != "" || replacement != "" {
					return fmt.Errorf("%s: unexpected go.mod replacement %+v", p.Name, r)
				}
				replacement = r.New.Path
			}
		}
		if version != p.Version || replacement != "./third_party/"+p.Name {
			return fmt.Errorf("%s go.mod: expected %s => ./third_party/%s, got %q => %q", p.Name, p.Version, p.Name, version, replacement)
		}
	}
	return nil
}

func Verify() error {
	if err := checkModule(); err != nil {
		return err
	}
	data, err := os.ReadFile(manifest)
	if err != nil {
		return err
	}
	var expected []entry
	if err = json.Unmarshal(data, &expected); err != nil {
		return fmt.Errorf("%s: %w", manifest, err)
	}
	if len(expected) != len(pins()) {
		return fmt.Errorf("%s: expected %d components, got %d", manifest, len(pins()), len(expected))
	}
	for i, p := range pins() {
		e := expected[i]
		if e.pin != p {
			return fmt.Errorf("%s lock: expected %+v, got %+v", p.Name, p, e.pin)
		}
		patch, err := fileHash(filepath.Join("patches", p.Patch))
		if err != nil {
			return fmt.Errorf("%s patch: %w", p.Name, err)
		}
		if patch != e.PatchSHA256 {
			return fmt.Errorf("%s patch: expected %s, got %s", p.Name, e.PatchSHA256, patch)
		}
		tree, err := treeHash(filepath.Join("third_party", p.Name))
		if err != nil {
			return fmt.Errorf("%s sources: %w", p.Name, err)
		}
		if tree != e.TreeSHA256 {
			return fmt.Errorf("%s tree: expected %s, got %s", p.Name, e.TreeSHA256, tree)
		}
		fmt.Printf("%s %s %s verified\n", p.Name, p.Revision, tree)
	}
	return nil
}

// PrintLock rebuilds each patched tree from a fresh detached checkout.
// Never derive expectations from files in the working tree.
func PrintLock() error {
	if err := checkModule(); err != nil {
		return err
	}
	temp, err := os.MkdirTemp("", "node-lock-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	var entries []entry
	for _, p := range pins() {
		dir := filepath.Join(temp, p.Name)
		patch, err := filepath.Abs(filepath.Join("patches", p.Patch))
		if err != nil {
			return err
		}
		if _, err = Git(".", "clone", "--no-local", "--no-checkout", filepath.Join("third_party", p.Name), dir); err != nil {
			return err
		}
		if _, err = Git(dir, "-c", "core.autocrlf=false", "checkout", "--detach", p.Revision); err != nil {
			return err
		}
		head, err := Git(dir, "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		if head != p.Revision {
			return fmt.Errorf("%s expected %s got %s", p.Name, p.Revision, head)
		}
		if _, err = Git(dir, "apply", patch); err != nil {
			return err
		}
		hash, err := fileHash(patch)
		if err != nil {
			return err
		}
		tree, err := treeHash(dir)
		if err != nil {
			return err
		}
		entries = append(entries, entry{p, hash, tree})
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(entries)
}
