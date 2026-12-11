package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestAuthSyncsPasswordAndReportsSambaFailure(t *testing.T) {
	authPath := filepath.Join(t.TempDir(), "auth.json")
	auth, err := newAuth(authPath)
	if err != nil {
		t.Fatal(err)
	}
	const username, password = "nook-user", "nook-password"
	var syncCalls int
	auth.setSambaPasswordSync(func(gotUser, gotPassword string) error {
		syncCalls++
		if gotUser != username || gotPassword != password {
			t.Errorf("sync credentials = %q, %q", gotUser, gotPassword)
		}
		return nil
	})
	setupBody, err := json.Marshal(creds{Username: username, Password: password})
	if err != nil {
		t.Fatal(err)
	}
	setupRequest := httptest.NewRequest(http.MethodPost, "/api/auth/setup", bytes.NewReader(setupBody))
	setupRequest.Header.Set("X-Requested-With", "nook")
	setupResponse := httptest.NewRecorder()
	auth.setup(setupResponse, setupRequest)
	if setupResponse.Code != http.StatusOK || syncCalls != 1 {
		t.Fatalf("setup response = %d, sync calls = %d, body = %s", setupResponse.Code, syncCalls, setupResponse.Body.String())
	}
	stored, err := os.ReadFile(authPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stored, []byte(password)) {
		t.Fatal("Nook password was stored in plaintext")
	}

	auth.setSambaPasswordSync(func(gotUser, gotPassword string) error {
		syncCalls++
		return os.ErrPermission
	})
	loginRequest := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader(setupBody))
	loginRequest.Header.Set("X-Requested-With", "nook")
	loginResponse := httptest.NewRecorder()
	auth.login(loginResponse, loginRequest)
	if loginResponse.Code != http.StatusOK || syncCalls != 2 {
		t.Fatalf("login response = %d, sync calls = %d, body = %s", loginResponse.Code, syncCalls, loginResponse.Body.String())
	}
	var result map[string]string
	if err := json.Unmarshal(loginResponse.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result["samba_warning"] == "" {
		t.Fatal("failed Samba sync did not produce a warning")
	}
}
