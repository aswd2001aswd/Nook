package main

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestComposeImportValidatesAndDeploys(t *testing.T) {
	dir := t.TempDir()
	var calls [][]string
	compose := &Compose{
		dataDir: dir,
		run: func(_ context.Context, _, name string, args ...string) (string, error) {
			if name != "docker" {
				t.Fatalf("unexpected command %q", name)
			}
			calls = append(calls, append([]string(nil), args...))
			if strings.Contains(strings.Join(args, " "), " up ") {
				return "Started", nil
			}
			return "", nil
		},
	}
	req := composeRequest(t, "media-stack", "services:\n  web:\n    image: nginx:alpine\n")
	res := httptest.NewRecorder()
	compose.importHandler(res, req)

	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.Code, res.Body.String())
	}
	if len(calls) != 2 || !reflect.DeepEqual(calls[0][len(calls[0])-2:], []string{"config", "--quiet"}) ||
		!reflect.DeepEqual(calls[1][len(calls[1])-2:], []string{"up", "--detach"}) {
		t.Fatalf("unexpected Compose commands: %#v", calls)
	}
	got, err := os.ReadFile(filepath.Join(dir, "compose", "media-stack", "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "services:\n  web:\n    image: nginx:alpine\n" {
		t.Fatalf("stored Compose file = %q", got)
	}
}

func TestComposeImportRejectsInvalidProjectBeforeRunning(t *testing.T) {
	called := false
	compose := &Compose{
		dataDir: t.TempDir(),
		run: func(context.Context, string, string, ...string) (string, error) {
			called = true
			return "", nil
		},
	}
	req := composeRequest(t, "../bad", "services: {}\n")
	res := httptest.NewRecorder()
	compose.importHandler(res, req)
	if res.Code != http.StatusBadRequest || called {
		t.Fatalf("status = %d, command called = %v", res.Code, called)
	}
}

func TestComposeImportAcceptsPastedYAML(t *testing.T) {
	dir := t.TempDir()
	var calls int
	compose := &Compose{
		dataDir: dir,
		run: func(_ context.Context, _, name string, args ...string) (string, error) {
			calls++
			return "", nil
		},
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	_ = writer.WriteField("project", "pasted-stack")
	_ = writer.WriteField("source", "paste")
	yaml := "services:\n  web:\n    image: nginx:alpine\n"
	_ = writer.WriteField("compose_text", yaml)
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/compose/import", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	res := httptest.NewRecorder()
	compose.importHandler(res, req)

	if res.Code != http.StatusOK || calls != 2 {
		t.Fatalf("status = %d, calls = %d, body = %s", res.Code, calls, res.Body.String())
	}
	got, err := os.ReadFile(filepath.Join(dir, "compose", "pasted-stack", "compose.yaml"))
	if err != nil || string(got) != yaml {
		t.Fatalf("stored YAML = %q, err = %v", got, err)
	}
}

func composeRequest(t *testing.T, project, content string) *http.Request {
	t.Helper()
	pr, pw := io.Pipe()
	writer := multipart.NewWriter(pw)
	go func() {
		_ = writer.WriteField("project", project)
		part, err := writer.CreateFormFile("compose", "compose.yaml")
		if err == nil {
			_, err = io.WriteString(part, content)
		}
		_ = writer.Close()
		_ = pw.CloseWithError(err)
	}()
	req := httptest.NewRequest(http.MethodPost, "/api/compose/import", pr)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return req
}
