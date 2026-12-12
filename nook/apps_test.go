package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func dockerTestClient(t *testing.T, server *httptest.Server) *http.Client {
	t.Helper()
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		cloned := r.Clone(r.Context())
		cloned.URL.Scheme, cloned.URL.Host = target.Scheme, target.Host
		return http.DefaultTransport.RoundTrip(cloned)
	})}
}

func TestAppInstallStoresBindDataUnderFilesData(t *testing.T) {
	var binds []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1.41/images/create":
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/v1.41/containers/create":
			var spec struct {
				HostConfig struct {
					Binds    []string
					NanoCpus int64
					Memory   int64
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
				t.Errorf("decode container spec: %v", err)
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			binds = spec.HostConfig.Binds
			if spec.HostConfig.NanoCpus != 1_500_000_000 || spec.HostConfig.Memory != 512*1024*1024 {
				t.Errorf("container resource limits = CPU %d, RAM %d; want 1500000000 NanoCPUs and 536870912 bytes",
					spec.HostConfig.NanoCpus, spec.HostConfig.Memory)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Id":"test-container"}`)
		case r.URL.Path == "/v1.41/containers/test-container/start":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	root := t.TempDir()
	dataDir := filepath.Join(root, "private-data")
	filesRoot := filepath.Join(root, "files")
	if err := os.MkdirAll(filepath.Join(filesRoot, "Data"), 0o755); err != nil {
		t.Fatal(err)
	}
	apps := newApps(Config{DataDir: dataDir, FilesRoot: filesRoot}, &Docker{client: dockerTestClient(t, server)})
	app := &App{
		ID: "jellyfin", Name: "Jellyfin", Image: "jellyfin/jellyfin",
		Volumes:  []VolumeMap{{Host: "{data}/config", Container: "/config"}},
		CPULimit: 1.5, MemoryLimitMB: 512,
	}
	if err := apps.install(app); err != nil {
		t.Fatal(err)
	}

	hostPath := filepath.Join(filesRoot, "Data", "jellyfin", "config")
	expected := hostPath + ":/config"
	if !reflect.DeepEqual(binds, []string{expected}) {
		t.Fatalf("container binds = %#v, want %#v", binds, []string{expected})
	}
	if _, err := os.Stat(hostPath); err != nil {
		t.Fatalf("app data directory was not created: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "appdata")); !os.IsNotExist(err) {
		t.Fatalf("legacy appdata path was unexpectedly created: %v", err)
	}
}

func TestValidateAppSettingsRejectsUnsafeValues(t *testing.T) {
	app := App{
		ID: "jellyfin", Image: "jellyfin/jellyfin:latest",
		Volumes: []VolumeMap{{Host: "{data}/../../etc", Container: "/config"}},
	}
	if err := validateAppSettings(app); err == nil {
		t.Fatal("volume path escaping Data was accepted")
	}
	app.Volumes[0].Host = "{data}/config"
	app.Env = map[string]string{"INVALID KEY": "value"}
	if err := validateAppSettings(app); err == nil {
		t.Fatal("invalid environment variable name was accepted")
	}
	app.Env = nil
	app.Image = "repo/image?tag=latest"
	if err := validateAppSettings(app); err == nil {
		t.Fatal("image containing query characters was accepted")
	}
	app.Image = "jellyfin/jellyfin"
	app.CPULimit = 1025
	if err := validateAppSettings(app); err == nil {
		t.Fatal("CPU limit above the maximum was accepted")
	}
	app.CPULimit = 0
	app.MemoryLimitMB = -1
	if err := validateAppSettings(app); err == nil {
		t.Fatal("negative RAM limit was accepted")
	}
	app.MemoryLimitMB = 5
	if err := validateAppSettings(app); err == nil {
		t.Fatal("RAM limit below Docker's minimum was accepted")
	}
}

func TestInstallHandlerRedeploysAndPersistsSettings(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "private-data")
	filesRoot := filepath.Join(root, "files")
	if err := os.MkdirAll(filepath.Join(filesRoot, "Data"), 0o755); err != nil {
		t.Fatal(err)
	}
	var calls []string
	var deployedImage string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.41/containers/json":
			_, _ = io.WriteString(w, `[{"Id":"oldcontainer123456","Names":["/nook-jellyfin"],"Image":"jellyfin/jellyfin:latest","State":"running","Status":"Up","Created":1,"Labels":{"nook.app":"jellyfin"},"Ports":[]}]`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1.41/images/create":
			_, _ = io.WriteString(w, "{\"status\":\"Downloading\",\"id\":\"layer-a\",\"progress\":\"25B / 100B\",\"progressDetail\":{\"current\":25,\"total\":100}}\n"+
				"{\"status\":\"Pull complete\",\"id\":\"layer-a\"}\n")
		case r.Method == http.MethodPost && r.URL.Path == "/v1.41/containers/create":
			var spec struct {
				Image string
			}
			if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
				t.Errorf("decode container spec: %v", err)
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			deployedImage = spec.Image
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Id":"newcontainer123456"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1.41/containers/oldcontainer/stop":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/v1.41/containers/newcontainer123456/start":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/v1.41/containers/oldcontainer":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/v1.41/containers/newcontainer123456/rename":
			if r.URL.Query().Get("name") != "nook-jellyfin" {
				t.Errorf("container rename query = %q", r.URL.RawQuery)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	apps := newApps(Config{DataDir: dataDir, FilesRoot: filesRoot}, &Docker{client: dockerTestClient(t, server)})
	settings := AppSettings{
		Image:         "jellyfin/jellyfin:stable",
		Ports:         []PortMap{{Host: 8097, Container: 8096}},
		Volumes:       []VolumeMap{{Host: "{data}/config", Container: "/config"}},
		Env:           map[string]string{"TZ": "UTC"},
		CPULimit:      2,
		MemoryLimitMB: 1024,
	}
	body, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/apps/jellyfin/install", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetPathValue("id", "jellyfin")
	res := httptest.NewRecorder()
	apps.installHandler(res, req)

	if res.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s", res.Code, res.Body.String())
	}
	apps.jobsMu.RLock()
	job := apps.jobs["jellyfin"]
	apps.jobsMu.RUnlock()
	if job == nil {
		t.Fatal("install job was not created")
	}
	var status appInstallStatus
	deadline := time.Now().Add(5 * time.Second)
	for {
		status = job.snapshot()
		if status.Status != "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("installation job did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	logOutput := strings.Join(status.Logs, "\n")
	if status.Status != "completed" || status.Progress != 100 ||
		!strings.Contains(logOutput, "layer-a: Downloading 25B / 100B") ||
		!strings.Contains(logOutput, "Installation complete.") {
		t.Fatalf("installation status = %#v", status)
	}
	if deployedImage != settings.Image {
		t.Fatalf("deployed image = %q, want %q", deployedImage, settings.Image)
	}
	wantCalls := []string{
		"GET /v1.41/containers/json",
		"POST /v1.41/images/create",
		"POST /v1.41/containers/create",
		"POST /v1.41/containers/oldcontainer/stop",
		"POST /v1.41/containers/newcontainer123456/start",
		"DELETE /v1.41/containers/oldcontainer",
		"POST /v1.41/containers/newcontainer123456/rename",
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("Docker call order = %#v, want %#v", calls, wantCalls)
	}
	overrides, err := apps.readOverrides()
	if err != nil {
		t.Fatal(err)
	}
	if overrides["jellyfin"].Image != settings.Image {
		t.Fatalf("saved image = %q, want %q", overrides["jellyfin"].Image, settings.Image)
	}
	if overrides["jellyfin"].CPULimit != settings.CPULimit || overrides["jellyfin"].MemoryLimitMB != settings.MemoryLimitMB {
		t.Fatalf("saved resource limits = CPU %v, RAM %d MiB; want CPU %v, RAM %d MiB",
			overrides["jellyfin"].CPULimit, overrides["jellyfin"].MemoryLimitMB, settings.CPULimit, settings.MemoryLimitMB)
	}
	statusReq := httptest.NewRequest(http.MethodGet, "/api/apps/jellyfin/install-progress", nil)
	statusReq.SetPathValue("id", "jellyfin")
	statusRes := httptest.NewRecorder()
	apps.installStatusHandler(statusRes, statusReq)
	var reported appInstallStatus
	if statusRes.Code != http.StatusOK || json.Unmarshal(statusRes.Body.Bytes(), &reported) != nil ||
		reported.Status != "completed" || reported.Progress != 100 || !strings.Contains(strings.Join(reported.Logs, "\n"), "layer-a: Downloading") {
		t.Fatalf("install status endpoint = %d %s", statusRes.Code, statusRes.Body.String())
	}
}

func TestBuiltinCatalogIncludesLinuxServerApps(t *testing.T) {
	apps := newApps(Config{}, nil)
	byID := map[string]App{}
	for _, app := range apps.catalog() {
		byID[app.ID] = app
	}
	if len(byID) != 252 {
		t.Fatalf("builtin catalog has %d apps, want 252", len(byID))
	}
	jellyfin, ok := byID["jellyfin"]
	if !ok || jellyfin.Image != "linuxserver/jellyfin:12.4ubu2604-ls63" {
		t.Fatalf("LinuxServer Jellyfin entry = %#v", jellyfin)
	}
}
