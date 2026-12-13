package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

const sourceTestCompose = `x-casaos:
  title:
    en_US: Example Stack
  description:
    en_US: A stack from an app list.
  icon: https://example.com/icon.png
services:
  web:
    image: example/web:latest
  database:
    image: postgres:latest
`

func makeAppSourceArchive(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for name, content := range entries {
		file, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func TestParseAppSourceArchiveConvertsCasaOSCompose(t *testing.T) {
	archive := makeAppSourceArchive(t, map[string]string{
		"linuxserver/Apps/Example/docker-compose.yml": sourceTestCompose,
		"linuxserver/Apps/Example/.env":               "PUID=1000\n",
	})
	apps, skipped, err := parseAppSourceArchive(archive, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if skipped != 0 || len(apps) != 1 {
		t.Fatalf("imported %d apps and skipped %d, want one imported and none skipped", len(apps), skipped)
	}
	app, err := parseAppCompose(apps[0].Compose, apps[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if apps[0].ID != "0123456789abcdef-example" || app.Name != "Example Stack" ||
		app.Description != "A stack from an app list." || app.IconURL != "https://example.com/icon.png" ||
		!app.Stack || app.ServiceCount != 2 {
		t.Fatalf("imported app = %#v, parsed app = %#v", apps[0], app)
	}
	if string(apps[0].EnvFile) != "PUID=1000\n" {
		t.Fatalf("imported stack environment = %q", apps[0].EnvFile)
	}
}

func TestParseAppSourceArchiveRejectsUnsafePaths(t *testing.T) {
	archive := makeAppSourceArchive(t, map[string]string{
		"linuxserver/Apps/Example/docker-compose.yml": sourceTestCompose,
		"../outside.txt": "not a manifest",
	})
	if _, _, err := parseAppSourceArchive(archive, "0123456789abcdef"); err == nil {
		t.Fatal("unsafe archive path was accepted")
	}
}

func TestNormalizeAppSourceComposeSetsLinuxServerEnvironmentDefaults(t *testing.T) {
	compose := []byte(`services:
  app:
    image: linuxserver/example:latest
    environment:
      PUID: $PUID
      PGID: ${PGID}
      TZ: ${TZ:-Etc/UTC}
`)
	normalized, err := normalizeAppSourceCompose(compose, "0123456789abcdef-example")
	if err != nil {
		t.Fatal(err)
	}
	app, err := parseAppCompose(normalized, "0123456789abcdef-example")
	if err != nil {
		t.Fatal(err)
	}
	if app.Env["PUID"] != "1000" || app.Env["PGID"] != "1000" || app.Env["TZ"] != "Etc/UTC" {
		t.Fatalf("normalized app environment = %#v", app.Env)
	}
}

func TestAddAndRemoveAppSourceKeepsCachedStackDefinition(t *testing.T) {
	dataDir := t.TempDir()
	apps := newApps(Config{DataDir: dataDir}, nil)
	archive := makeAppSourceArchive(t, map[string]string{
		"linuxserver/Apps/Example/docker-compose.yml": sourceTestCompose,
	})
	apps.fetchSource = func(context.Context, *url.URL) ([]byte, error) {
		return archive, nil
	}

	body := []byte(`{"url":"https://catalog.example/linuxserver.zip"}`)
	addReq := httptest.NewRequest(http.MethodPost, "/api/app-sources", bytes.NewReader(body))
	addRes := httptest.NewRecorder()
	apps.addAppSourceHandler(addRes, addReq)
	var added appSourceResponse
	var addDetails struct {
		appSourceResponse
		SkippedCount int `json:"skipped_count"`
	}
	if addRes.Code != http.StatusCreated || json.Unmarshal(addRes.Body.Bytes(), &addDetails) != nil ||
		addDetails.AppCount != 1 || addDetails.SkippedCount != 0 {
		t.Fatalf("add app list response = %d %s", addRes.Code, addRes.Body.String())
	}
	added = addDetails.appSourceResponse

	appCatalog, err := apps.catalog()
	if err != nil || len(appCatalog) != 1 || !appCatalog[0].Available || !appCatalog[0].Stack {
		t.Fatalf("catalog after adding source = %#v, error = %v", appCatalog, err)
	}

	removeReq := httptest.NewRequest(http.MethodDelete, "/api/app-sources/"+added.ID, nil)
	removeReq.SetPathValue("id", added.ID)
	removeRes := httptest.NewRecorder()
	apps.removeAppSourceHandler(removeRes, removeReq)
	if removeRes.Code != http.StatusOK {
		t.Fatalf("remove app list response = %d %s", removeRes.Code, removeRes.Body.String())
	}

	listRes := httptest.NewRecorder()
	apps.appSourcesHandler(listRes, httptest.NewRequest(http.MethodGet, "/api/app-sources", nil))
	var sources []appSourceResponse
	if listRes.Code != http.StatusOK || json.Unmarshal(listRes.Body.Bytes(), &sources) != nil || len(sources) != 0 {
		t.Fatalf("app lists after removal = %d %s", listRes.Code, listRes.Body.String())
	}

	apps = newApps(Config{DataDir: dataDir}, nil)
	appCatalog, err = apps.catalog()
	if err != nil || len(appCatalog) != 1 || appCatalog[0].Available {
		t.Fatalf("cached catalog after removal = %#v, error = %v", appCatalog, err)
	}
	stack, err := apps.stackApp(appCatalog[0].ID)
	if err != nil || !stack.Stack || len(stack.composeFile) == 0 {
		t.Fatalf("cached stack after removal = %#v, error = %v", stack, err)
	}
}

func TestValidateAppSourceURLRequiresPublicHTTPS(t *testing.T) {
	for _, raw := range []string{
		"http://example.com/apps.zip",
		"https://127.0.0.1/apps.zip",
		"https://user:password@example.com/apps.zip",
	} {
		if _, err := validateAppSourceURL(raw); err == nil {
			t.Errorf("validateAppSourceURL(%q) accepted an unsafe URL", raw)
		}
	}
	if _, err := validateAppSourceURL("https://catalog.example/apps.zip"); err != nil {
		t.Fatalf("valid HTTPS URL rejected: %v", err)
	}
}
