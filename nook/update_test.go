package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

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
