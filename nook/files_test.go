package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFilesTextReadAndSave(t *testing.T) {
	root := t.TempDir()
	files, err := newFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(root, "notes.md")
	if err := os.WriteFile(filePath, []byte("before"), 0o640); err != nil {
		t.Fatal(err)
	}

	read := httptest.NewRecorder()
	files.textHandler(read, httptest.NewRequest(http.MethodGet, "/api/files/text?path=notes.md", nil))
	if read.Code != http.StatusOK || read.Body.String() != "{\"content\":\"before\"}\n" {
		t.Fatalf("read response = %d %q", read.Code, read.Body.String())
	}

	body, err := json.Marshal(textFileBody{Path: "notes.md", Content: "after\n"})
	if err != nil {
		t.Fatal(err)
	}
	save := httptest.NewRecorder()
	files.textHandler(save, httptest.NewRequest(http.MethodPut, "/api/files/text", bytes.NewReader(body)))
	if save.Code != http.StatusOK {
		t.Fatalf("save status = %d, body = %s", save.Code, save.Body.String())
	}
	got, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "after\n" {
		t.Fatalf("saved content = %q", got)
	}
	info, err := os.Stat(filePath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("saved permissions = %o, want 640", info.Mode().Perm())
	}
}

func TestFilesCreateTextFileWithoutOverwriting(t *testing.T) {
	root := t.TempDir()
	files, err := newFiles(root)
	if err != nil {
		t.Fatal(err)
	}

	request := func(name string) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(pathBody{Path: "Documents", Name: name})
		if err != nil {
			t.Fatal(err)
		}
		res := httptest.NewRecorder()
		files.createHandler(res, httptest.NewRequest(http.MethodPost, "/api/files/create", bytes.NewReader(body)))
		return res
	}
	if err := os.Mkdir(filepath.Join(root, "Documents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if res := request("notes.md"); res.Code != http.StatusOK {
		t.Fatalf("create status = %d, body = %s", res.Code, res.Body.String())
	}
	filePath := filepath.Join(root, "Documents", "notes.md")
	if got, err := os.ReadFile(filePath); err != nil || len(got) != 0 {
		t.Fatalf("created file = %q, err = %v", got, err)
	}

	original := []byte("keep me")
	if err := os.WriteFile(filePath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if res := request("notes.md"); res.Code != http.StatusConflict {
		t.Fatalf("duplicate create status = %d, want %d", res.Code, http.StatusConflict)
	}
	if got, err := os.ReadFile(filePath); err != nil || !bytes.Equal(got, original) {
		t.Fatalf("duplicate create changed file to %q, err = %v", got, err)
	}
	if res := request("image.png"); res.Code != http.StatusBadRequest {
		t.Fatalf("unsupported extension status = %d, want %d", res.Code, http.StatusBadRequest)
	}
}

func TestFilesCreateRejectsSymlinkedDirectoryOutsideRoot(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	files, err := newFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(pathBody{Path: "linked", Name: "notes.txt"})
	if err != nil {
		t.Fatal(err)
	}
	res := httptest.NewRecorder()
	files.createHandler(res, httptest.NewRequest(http.MethodPost, "/api/files/create", bytes.NewReader(body)))
	if res.Code != http.StatusBadRequest {
		t.Fatalf("symlinked directory create status = %d, want %d", res.Code, http.StatusBadRequest)
	}
	if _, err := os.Stat(filepath.Join(outside, "notes.txt")); !os.IsNotExist(err) {
		t.Fatalf("created file through symlink: %v", err)
	}
}

func TestMountPointAtOrBelowDetectsMountAndParent(t *testing.T) {
	mountInfo := []byte("36 25 0:32 / /home/Network/Media\\040Drive rw,relatime - cifs //nas/media rw\n")
	for _, path := range []string{"/home/Network", "/home/Network/Media Drive"} {
		if !mountPointAtOrBelow(path, mountInfo) {
			t.Errorf("mount point beneath %q was not detected", path)
		}
	}
	if mountPointAtOrBelow("/home/NetworkOther", mountInfo) {
		t.Fatal("a sibling path was incorrectly treated as containing a mount point")
	}
}

func TestFilesTextRejectsUnsupportedBinaryAndOversizedContent(t *testing.T) {
	root := t.TempDir()
	files, err := newFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "data.txt"), []byte{'x', 0, 'y'}, 0o600); err != nil {
		t.Fatal(err)
	}
	read := httptest.NewRecorder()
	files.textHandler(read, httptest.NewRequest(http.MethodGet, "/api/files/text?path=data.txt", nil))
	if read.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("binary text status = %d, want %d", read.Code, http.StatusUnsupportedMediaType)
	}

	original := []byte("safe")
	if err := os.WriteFile(filepath.Join(root, "notes.txt"), original, 0o600); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(textFileBody{Path: "notes.txt", Content: strings.Repeat("x", maxEditableFileSize+1)})
	if err != nil {
		t.Fatal(err)
	}
	save := httptest.NewRecorder()
	files.textHandler(save, httptest.NewRequest(http.MethodPut, "/api/files/text", bytes.NewReader(body)))
	if save.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized save status = %d, want %d", save.Code, http.StatusRequestEntityTooLarge)
	}
	got, err := os.ReadFile(filepath.Join(root, "notes.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, original) {
		t.Fatalf("oversized save changed file: %q", got)
	}
}

func TestFilesTextRejectsSymlinkOutsideRoot(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link.txt")); err != nil {
		t.Fatal(err)
	}
	files, err := newFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	read := httptest.NewRecorder()
	files.textHandler(read, httptest.NewRequest(http.MethodGet, "/api/files/text?path=link.txt", nil))
	if read.Code != http.StatusBadRequest {
		t.Fatalf("symlink read status = %d, want %d", read.Code, http.StatusBadRequest)
	}
	body, err := json.Marshal(textFileBody{Path: "link.txt", Content: "changed"})
	if err != nil {
		t.Fatal(err)
	}
	save := httptest.NewRecorder()
	files.textHandler(save, httptest.NewRequest(http.MethodPut, "/api/files/text", bytes.NewReader(body)))
	if save.Code != http.StatusBadRequest {
		t.Fatalf("symlink save status = %d, want %d", save.Code, http.StatusBadRequest)
	}
	got, err := os.ReadFile(outside)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "private" {
		t.Fatalf("symlink target changed to %q", got)
	}
}

func TestFilesPreviewAllowsSafeInlineTypesOnly(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "photo.png"), []byte("png data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "page.svg"), []byte("<svg/>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "page.html"), []byte("<h1>plain text</h1>"), 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := newFiles(root)
	if err != nil {
		t.Fatal(err)
	}

	image := httptest.NewRecorder()
	files.previewHandler(image, httptest.NewRequest(http.MethodGet, "/api/files/preview?path=photo.png", nil))
	if image.Code != http.StatusOK || image.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("image preview = %d, %q", image.Code, image.Header().Get("Content-Type"))
	}

	html := httptest.NewRecorder()
	files.previewHandler(html, httptest.NewRequest(http.MethodGet, "/api/files/preview?path=page.html", nil))
	if html.Code != http.StatusOK || html.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("HTML text preview = %d, %q", html.Code, html.Header().Get("Content-Type"))
	}

	svg := httptest.NewRecorder()
	files.previewHandler(svg, httptest.NewRequest(http.MethodGet, "/api/files/preview?path=page.svg", nil))
	if svg.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("SVG preview status = %d, want %d", svg.Code, http.StatusUnsupportedMediaType)
	}
}
