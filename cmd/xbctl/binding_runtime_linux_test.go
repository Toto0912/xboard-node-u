package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestNextDirectoryUsesServiceDefinition(t *testing.T) {
	bin := t.TempDir()
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' \"$TEST_SERVICE_DIR\"\n"
	if err := os.WriteFile(filepath.Join(bin, "rc-service"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("TEST_SERVICE_DIR", dir)
	got, err := nextBindingDirectory(openRC, "/old", int32(os.Getpid()))
	if err != nil || got != dir {
		t.Fatalf("next directory = %q, error = %v", got, err)
	}
	t.Setenv("TEST_SERVICE_DIR", filepath.Join(dir, "missing"))
	if _, err := nextBindingDirectory(openRC, dir, int32(os.Getpid())); err == nil {
		t.Fatal("unusable service working directory passed preflight")
	}
}

func TestHealthConnectionBelongsToManagedProcess(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer s.Close()
	port := s.Listener.Addr().(*net.TCPAddr).Port
	if err := verifyNodeHealth(context.Background(), int32(os.Getpid()), port); err != nil {
		t.Fatalf("own health listener: %v", err)
	}
	if err := verifyNodeHealth(context.Background(), int32(os.Getppid()), port); err == nil {
		t.Fatal("another process's HTTP 200 was accepted")
	}
}

func TestUnhealthyResponseRequiresManagedOwner(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	port := server.Listener.Addr().(*net.TCPAddr).Port
	if err := verifyNodeHealth(t.Context(), int32(os.Getpid()), port); !errors.Is(err, errNodeUnhealthy) {
		t.Fatalf("managed 503 should be down: %v", err)
	}
	if err := verifyNodeHealth(t.Context(), int32(os.Getppid()), port); err == nil || errors.Is(err, errNodeUnhealthy) {
		t.Fatalf("foreign 503 should have unconfirmed ownership: %v", err)
	}
}
