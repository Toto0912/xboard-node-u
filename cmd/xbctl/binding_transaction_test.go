package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestBindingFilesSurviveRejectedCandidateOrFailedStart(t *testing.T) {
	for _, rejectEarly := range []bool{true, false} {
		dir := t.TempDir()
		config := filepath.Join(dir, "config.yml")
		creds := filepath.Join(dir, "credentials.env")
		meta := filepath.Join(dir, "install-meta.json")
		if err := os.WriteFile(config, []byte("old"), 0600); err != nil {
			t.Fatal(err)
		}
		files := []bindingFile{{creds, []byte("new credentials"), 0600}, {meta, []byte("metadata"), 0644}, {config, []byte("candidate"), 0600}}
		read := func(path string) string {
			t.Helper()
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			return string(data)
		}
		denied := errors.New("rejected")
		started := false
		err := transactBindingFiles(files, func(staged map[string]string) error {
			if read(staged[config]) != "candidate" || read(staged[creds]) != "new credentials" || read(config) != "old" {
				t.Fatal("incorrect staged deployment")
			}
			if rejectEarly {
				return denied
			}
			return nil
		}, func() error {
			started = true
			if read(config) != "candidate" || read(meta) != "metadata" {
				t.Fatal("incomplete deployment at start")
			}
			return denied
		})
		if !errors.Is(err, denied) || started == rejectEarly || read(config) != "old" {
			t.Fatal("incorrect rollback", started, err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 1 {
			t.Fatal("rollback left files behind", entries, err)
		}
	}
}

func TestConfigInitMissingHealthPort(t *testing.T) {
	if err := runConfigInit([]string{"--health-port"}); err == nil || err.Error() != "missing value for --health-port" {
		t.Fatalf("unexpected error: %v", err)
	}
}
