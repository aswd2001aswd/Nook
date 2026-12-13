package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestUpdateCommandsUseDownloadedSourceDirectory(t *testing.T) {
	var calls [][]string
	manager := &UpdateManager{
		run: func(_ context.Context, stdin, name string, args ...string) (string, error) {
			if stdin != "" {
				t.Fatalf("unexpected stdin for %s: %q", name, stdin)
			}
			calls = append(calls, append([]string{name}, args...))
			if name == "git" {
				return "abcdef123456\n", nil
			}
			return "", nil
		},
	}
	ctx := context.Background()
	gitDir := filepath.Join(t.TempDir(), "checkout")
	revision, err := manager.downloadedRevision(ctx, gitDir)
	if err != nil || revision != "abcdef123456" {
		t.Fatalf("downloaded revision = %q, error = %v", revision, err)
	}
	sourceDir := filepath.Join(gitDir, "nook")
	binaryPath := filepath.Join(gitDir, "nook-update")
	if _, err := manager.buildDownloadedSource(ctx, sourceDir, binaryPath); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"git", "-C", gitDir, "rev-parse", "--short=12", "HEAD"},
		{"go", "-C", sourceDir, "build", "-trimpath", "-ldflags", "-s -w", "-o", binaryPath, "."},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("update commands = %#v, want %#v", calls, want)
	}
}

func TestInstallBinaryReplacesDestination(t *testing.T) {
	dir := t.TempDir()
	destination := filepath.Join(dir, "nook")
	source := filepath.Join(dir, "nook.new")

	if err := os.WriteFile(destination, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := installBinary(destination, source); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "new" {
		t.Fatalf("destination = %q, want new", data)
	}
	info, err := os.Stat(destination)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o111 == 0 {
		t.Fatal("installed binary is not executable")
	}
}

func TestUpdateStatusHandler(t *testing.T) {
	manager := newUpdateManager()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/update/status", nil)

	manager.statusHandler(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if body := recorder.Body.String(); body == "" {
		t.Fatal("status response was empty")
	}
}
