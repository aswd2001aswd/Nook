package main

import (
	"bytes"
	"context"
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
					Binds  []string
					Memory int64
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
				t.Errorf("decode container spec: %v", err)
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			binds = spec.HostConfig.Binds
			if spec.HostConfig.Memory != 512*1024*1024 {
				t.Errorf("container RAM limit = %d; want 536870912 bytes", spec.HostConfig.Memory)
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
		Volumes:       []VolumeMap{{Host: "{data}/config", Container: "/config"}},
		MemoryLimitMB: 512,
	}
	if err := apps.install(app); err != nil {
		t.Fatal(err)
	}

	hostPath := filepath.Join(filesRoot, "Data", "Jellyfin", "config")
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
		ID: "jellyfin", Name: "Jellyfin", Image: "jellyfin/jellyfin:latest",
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
	app.Name = "../outside"
	if err := validateAppSettings(app); err == nil {
		t.Fatal("unsafe app name was accepted as a data folder")
	}
	app.Name = "Jellyfin"
	app.MemoryLimitMB = -1
	if err := validateAppSettings(app); err == nil {
		t.Fatal("negative RAM limit was accepted")
	}
	app.MemoryLimitMB = 5
	if err := validateAppSettings(app); err == nil {
		t.Fatal("RAM limit below Docker's minimum was accepted")
	}
}

func TestValidateAppSettingsAcceptsCasaOSConfiguration(t *testing.T) {
	app := App{
		ID: "jellyfin", Name: "Jellyfin", Image: "linuxserver/jellyfin:latest",
		IconURL: "https://example.com/icon.png", WebUI: "http://{host}:8096/", Network: "bridge",
		Ports: []PortMap{{Host: 7359, Container: 7359, Protocol: "tcp"}},
		Volumes: []VolumeMap{
			{Host: "/DATA/Media", Container: "/Media"},
			{Host: "/DATA/AppData/Jellyfin/config", Container: "/config"},
		},
		Env:     map[string]string{"PGID": "1000", "PUID": "1000", "TZ": "Etc/UTC"},
		Devices: []DeviceMap{{Host: "/dev/dri", Container: "/dev/dri", Permissions: "rwm"}},
		Command: []string{"--example-flag"}, CPUShares: 1024, RestartPolicy: "always",
		Capabilities: []string{"NET_ADMIN"}, Hostname: "jellyfin",
	}
	if err := validateAppSettings(app); err != nil {
		t.Fatalf("valid CasaOS-style settings were rejected: %v", err)
	}
	app.Volumes[0].Host = "/DATA/../../etc"
	if err := validateAppSettings(app); err == nil {
		t.Fatal("volume path escaping Files was accepted")
	}
	app.Volumes[0].Host = "/DATA/Media"
	app.Ports[0].Protocol = "sctp"
	if err := validateAppSettings(app); err == nil {
		t.Fatal("unsupported port protocol was accepted")
	}
}

func TestCreateContainerMapsCasaOSSettings(t *testing.T) {
	var spec map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.41/containers/create" {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
			t.Errorf("decode container spec: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"Id":"test-container"}`)
	}))
	defer server.Close()
	filesRoot := t.TempDir()
	apps := newApps(Config{FilesRoot: filesRoot}, &Docker{client: dockerTestClient(t, server)})
	app := &App{
		ID: "jellyfin", Name: "Jellyfin", Image: "linuxserver/jellyfin:latest",
		Network: "bridge", Ports: []PortMap{{Host: 7359, Container: 7359, Protocol: "udp"}},
		Volumes: []VolumeMap{
			{Host: "/DATA/Media", Container: "/Media"},
			{Host: "/DATA/AppData/Jellyfin/config", Container: "/config"},
		},
		Env: map[string]string{"TZ": "Etc/UTC"}, Devices: []DeviceMap{{Host: "/dev/dri", Container: "/dev/dri", Permissions: "rwm"}},
		Command: []string{"--example-flag"}, Privileged: true, CPUShares: 1024,
		RestartPolicy: "always", Capabilities: []string{"NET_ADMIN"}, Hostname: "jellyfin",
	}
	if _, err := apps.createContainer(app, "nook-jellyfin"); err != nil {
		t.Fatal(err)
	}
	rawHostConfig, ok := spec["HostConfig"].(map[string]any)
	if !ok {
		t.Fatalf("HostConfig = %#v", spec["HostConfig"])
	}
	if rawHostConfig["NetworkMode"] != "bridge" || rawHostConfig["CpuShares"] != float64(1024) ||
		rawHostConfig["Privileged"] != true {
		t.Fatalf("HostConfig settings = %#v", rawHostConfig)
	}
	if rawHostConfig["RestartPolicy"].(map[string]any)["Name"] != "always" {
		t.Fatalf("restart policy = %#v", rawHostConfig["RestartPolicy"])
	}
	if _, ok := rawHostConfig["PortBindings"].(map[string]any)["7359/udp"]; !ok {
		t.Fatalf("UDP port binding missing: %#v", rawHostConfig["PortBindings"])
	}
	wantBinds := []any{
		filepath.Join(filesRoot, "Media") + ":/Media",
		filepath.Join(filesRoot, "Data", "Jellyfin", "config") + ":/config",
	}
	if !reflect.DeepEqual(rawHostConfig["Binds"], wantBinds) {
		t.Fatalf("volume binds = %#v, want %#v", rawHostConfig["Binds"], wantBinds)
	}
	if spec["Hostname"] != "jellyfin" || !reflect.DeepEqual(spec["Cmd"], []any{"--example-flag"}) {
		t.Fatalf("container fields = %#v", spec)
	}
	if spec["Labels"].(map[string]any)["nook.app-data-folder"] != "Jellyfin" {
		t.Fatalf("data folder label = %#v", spec["Labels"])
	}
}

func TestMigrateLegacyAppDataCanRollback(t *testing.T) {
	filesRoot := t.TempDir()
	dataRoot := filepath.Join(filesRoot, "Data")
	legacyDir := filepath.Join(dataRoot, "legacy-app")
	legacyConfig := filepath.Join(legacyDir, "config")
	if err := os.MkdirAll(legacyConfig, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyConfig, "settings.json"), []byte("settings"), 0o600); err != nil {
		t.Fatal(err)
	}

	apps := newApps(Config{FilesRoot: filesRoot}, nil)
	restore, err := apps.migrateLegacyAppData(App{ID: "legacy-app", Name: "Legacy App"})
	if err != nil {
		t.Fatal(err)
	}
	appNameDir := filepath.Join(dataRoot, "Legacy App")
	if _, err := os.Stat(filepath.Join(appNameDir, "config", "settings.json")); err != nil {
		t.Fatalf("migrated app data is missing: %v", err)
	}
	if _, err := os.Stat(legacyDir); !os.IsNotExist(err) {
		t.Fatalf("legacy folder still exists after migration: %v", err)
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(legacyConfig, "settings.json")); err != nil {
		t.Fatalf("legacy app data was not restored: %v", err)
	}
	if _, err := os.Stat(appNameDir); !os.IsNotExist(err) {
		t.Fatalf("app-name folder still exists after rollback: %v", err)
	}
}

func TestMigrateAppDataCanRenameAndRollback(t *testing.T) {
	filesRoot := t.TempDir()
	oldDir := filepath.Join(filesRoot, "Data", "Old Name")
	newDir := filepath.Join(filesRoot, "Data", "New Name")
	if err := os.MkdirAll(filepath.Join(oldDir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	apps := newApps(Config{FilesRoot: filesRoot}, nil)
	restore, err := apps.migrateAppData(App{ID: "my-app", Name: "New Name"}, "Old Name")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(newDir, "config")); err != nil {
		t.Fatalf("app data was not moved to the renamed folder: %v", err)
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(oldDir, "config")); err != nil {
		t.Fatalf("app data was not restored after rollback: %v", err)
	}
	if _, err := os.Stat(newDir); !os.IsNotExist(err) {
		t.Fatalf("renamed app folder still exists after rollback: %v", err)
	}
}

func TestInstallHandlerRedeploysAndPersistsSettings(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "private-data")
	filesRoot := filepath.Join(root, "files")
	if err := os.MkdirAll(filepath.Join(filesRoot, "Data"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldConfig := filepath.Join(filesRoot, "Data", "Jellyfin", "config")
	if err := os.MkdirAll(oldConfig, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldConfig, "settings.json"), []byte("settings"), 0o600); err != nil {
		t.Fatal(err)
	}
	appsDir := filepath.Join(root, "apps")
	appDir := filepath.Join(appsDir, "jellyfin")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	compose := []byte(`x-nook:
  name: Jellyfin
services:
  jellyfin:
    image: jellyfin/jellyfin:latest
    ports:
      - target: 8096
        published: 8096
    volumes:
      - type: bind
        source: /DATA/AppData/Jellyfin/config
        target: /config
`)
	if err := os.WriteFile(filepath.Join(appDir, "docker.yml"), compose, 0o600); err != nil {
		t.Fatal(err)
	}
	var calls []string
	var deployedImage string
	var deployedBinds []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.41/containers/json":
			_, _ = io.WriteString(w, `[{"Id":"oldcontainer123456","Names":["/nook-jellyfin"],"Image":"jellyfin/jellyfin:latest","State":"running","Status":"Up","Created":1,"Labels":{"nook.app":"jellyfin","nook.app-data-folder":"Jellyfin"},"Ports":[]}]`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1.41/images/create":
			_, _ = io.WriteString(w, "{\"status\":\"Downloading\",\"id\":\"layer-a\",\"progress\":\"25B / 100B\",\"progressDetail\":{\"current\":25,\"total\":100}}\n"+
				"{\"status\":\"Pull complete\",\"id\":\"layer-a\"}\n")
		case r.Method == http.MethodPost && r.URL.Path == "/v1.41/containers/create":
			var spec struct {
				Image      string
				HostConfig struct{ Binds []string }
			}
			if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
				t.Errorf("decode container spec: %v", err)
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			deployedImage = spec.Image
			deployedBinds = spec.HostConfig.Binds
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
	apps := newApps(Config{DataDir: dataDir, FilesRoot: filesRoot, AppsDir: appsDir}, &Docker{client: dockerTestClient(t, server)})
	newTitle := "Jellyfin Updated"
	settings := AppSettings{
		Name:          &newTitle,
		Image:         "jellyfin/jellyfin:stable",
		Ports:         []PortMap{{Host: 8097, Container: 8096}},
		Volumes:       []VolumeMap{{Host: "/DATA/AppData/Jellyfin/config", Container: "/config"}},
		Env:           map[string]string{"TZ": "UTC"},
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
	newConfig := filepath.Join(filesRoot, "Data", newTitle, "config")
	if !reflect.DeepEqual(deployedBinds, []string{newConfig + ":/config"}) {
		t.Fatalf("deployed binds = %#v, want renamed app-data bind %q", deployedBinds, newConfig+":/config")
	}
	if _, err := os.Stat(filepath.Join(newConfig, "settings.json")); err != nil {
		t.Fatalf("app data was not preserved during title change: %v", err)
	}
	if _, err := os.Stat(oldConfig); !os.IsNotExist(err) {
		t.Fatalf("old app data folder still exists after title change: %v", err)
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
	if overrides["jellyfin"].Name == nil || *overrides["jellyfin"].Name != newTitle ||
		overrides["jellyfin"].Volumes[0].Host != "/DATA/AppData/Jellyfin Updated/config" {
		t.Fatalf("saved renamed app settings = %#v", overrides["jellyfin"])
	}
	if overrides["jellyfin"].MemoryLimitMB != settings.MemoryLimitMB {
		t.Fatalf("saved RAM limit = %d MiB, want %d MiB",
			overrides["jellyfin"].MemoryLimitMB, settings.MemoryLimitMB)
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

func TestCatalogHasNoBundledApps(t *testing.T) {
	apps := newApps(Config{DataDir: t.TempDir()}, nil)
	catalog, err := apps.catalog()
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog) != 0 {
		t.Fatalf("catalog without configured sources has %d apps, want none", len(catalog))
	}
}

func TestParseAppCompose(t *testing.T) {
	data := []byte(`x-nook:
  name: Demo App
  description: Test app
  icon: "📦"
  web_ui: "http://{host}:8080/"
services:
  demo:
    image: example/demo:latest
    ports:
      - target: 80
        published: 8080
        protocol: tcp
    volumes:
      - type: bind
        source: "${NOOK_APP_DATA:-./data}/config"
        target: /config
    devices:
      - /dev/dri:/dev/dri:rwm
    environment:
      TZ: Etc/UTC
    restart: unless-stopped
`)
	app, err := parseAppCompose(data, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if app.ID != "demo" || app.Name != "Demo App" || app.Image != "example/demo:latest" ||
		app.WebUI != "http://{host}:8080/" || app.RestartPolicy != "unless-stopped" {
		t.Fatalf("parsed app = %#v", app)
	}
	if len(app.Ports) != 1 || app.Ports[0] != (PortMap{Host: 8080, Container: 80, Protocol: "tcp"}) {
		t.Fatalf("parsed ports = %#v", app.Ports)
	}
	if len(app.Volumes) != 1 || app.Volumes[0] != (VolumeMap{Host: "{data}/config", Container: "/config"}) {
		t.Fatalf("parsed volumes = %#v", app.Volumes)
	}
	if app.Env["TZ"] != "Etc/UTC" {
		t.Fatalf("parsed environment = %#v", app.Env)
	}
	if len(app.Devices) != 1 || app.Devices[0] != (DeviceMap{
		Host: "/dev/dri", Container: "/dev/dri", Permissions: "rwm",
	}) {
		t.Fatalf("parsed devices = %#v", app.Devices)
	}
}

func TestParseAppComposeStack(t *testing.T) {
	data := []byte(`x-nook:
  name: Demo Stack
services:
  api:
    image: example/api:latest
    depends_on:
      - database
  database:
    image: postgres:latest
    volumes:
      - db-data:/var/lib/postgresql/data
volumes:
  db-data:
`)
	app, err := parseAppCompose(data, "demo-stack")
	if err != nil {
		t.Fatal(err)
	}
	if !app.Stack || app.ServiceCount != 2 || app.ID != "demo-stack" ||
		app.ComposeProject != "nook-demo-stack" || app.Name != "Demo Stack" ||
		string(app.composeFile) != string(data) {
		t.Fatalf("parsed stack = %#v", app)
	}
}

func TestInstallAndManageComposeStack(t *testing.T) {
	const composeYAML = `x-nook:
  name: Demo Stack
services:
  api:
    image: example/api:latest
    depends_on:
      - database
    volumes:
      - type: bind
        source: "${NOOK_APP_DATA:-./data}/api"
        target: /data
  database:
    image: postgres:latest
volumes:
  db-data:
`
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	filesRoot := filepath.Join(root, "files")
	appsDir := filepath.Join(root, "extra-apps")
	appDir := filepath.Join(appsDir, "demo-stack")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "docker.yml"), []byte(composeYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, ".env"), []byte("API_ENV=test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var composeCalls [][]string
	stackPresent := false
	dockerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.41/containers/json" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if stackPresent {
			_, _ = io.WriteString(w, `[{"Id":"0123456789abcdef","Names":["/demo-stack-api-1"],"Image":"example/api:latest","State":"running","Status":"Up","Labels":{"com.docker.compose.project":"nook-demo-stack"}}]`)
			return
		}
		_, _ = io.WriteString(w, `[]`)
	}))
	defer dockerServer.Close()
	apps := newApps(Config{DataDir: dataDir, FilesRoot: filesRoot, AppsDir: appsDir},
		&Docker{client: dockerTestClient(t, dockerServer)})
	apps.run = func(_ context.Context, _, name string, args ...string) (string, error) {
		if name != "docker" {
			t.Fatalf("unexpected command %q", name)
		}
		composeCalls = append(composeCalls, append([]string(nil), args...))
		return "stack operation completed", nil
	}
	catalog, err := apps.catalog()
	if err != nil {
		t.Fatal(err)
	}
	var app App
	for _, entry := range catalog {
		if entry.ID == "demo-stack" {
			app = entry
			break
		}
	}
	if app.ID == "" || app.composeDir != appDir {
		t.Fatalf("external stack was not loaded from its app folder: %#v", app)
	}
	job := newAppInstallJob()
	apps.runStackInstallJob(app, job)
	if status := job.snapshot(); status.Status != "completed" {
		t.Fatalf("stack install status = %#v", status)
	}
	if len(composeCalls) != 2 || !reflect.DeepEqual(composeCalls[0][len(composeCalls[0])-2:], []string{"config", "--quiet"}) ||
		!reflect.DeepEqual(composeCalls[1][len(composeCalls[1])-6:], []string{"up", "--detach", "--remove-orphans", "--pull", "always", "--build"}) {
		t.Fatalf("unexpected stack install commands: %#v", composeCalls)
	}
	stackDir := apps.stackDir(app)
	gotCompose, err := os.ReadFile(filepath.Join(stackDir, "compose.yaml"))
	if err != nil || string(gotCompose) != composeYAML {
		t.Fatalf("stored stack Compose YAML = %q, err = %v", gotCompose, err)
	}
	gotEnv, err := os.ReadFile(filepath.Join(stackDir, ".env"))
	wantData := filepath.Join(filesRoot, "Data", "Demo Stack")
	if err != nil || !strings.Contains(string(gotEnv), wantData) {
		t.Fatalf("stored stack environment = %q, err = %v", gotEnv, err)
	}

	stackPresent = true
	listReq := httptest.NewRequest(http.MethodGet, "/api/apps", nil)
	listRes := httptest.NewRecorder()
	apps.listHandler(listRes, listReq)
	var catalogRows []struct {
		ID        string `json:"id"`
		Installed bool   `json:"installed"`
		Stack     bool   `json:"stack"`
	}
	if err := json.Unmarshal(listRes.Body.Bytes(), &catalogRows); err != nil {
		t.Fatal(err)
	}
	foundStack := false
	for _, row := range catalogRows {
		if row.ID == "demo-stack" {
			foundStack = row.Installed && row.Stack
			break
		}
	}
	if listRes.Code != http.StatusOK || !foundStack {
		t.Fatalf("stack catalog row not marked installed: status=%d body=%s", listRes.Code, listRes.Body.String())
	}

	actionReq := httptest.NewRequest(http.MethodPost, "/api/apps/demo-stack/stack/stop", nil)
	actionReq.SetPathValue("id", "demo-stack")
	actionReq.SetPathValue("action", "stop")
	actionRes := httptest.NewRecorder()
	apps.stackActionHandler(actionRes, actionReq)
	if actionRes.Code != http.StatusOK || !reflect.DeepEqual(composeCalls[len(composeCalls)-1][len(composeCalls[len(composeCalls)-1])-1:], []string{"stop"}) {
		t.Fatalf("stack stop returned %d %s; commands = %#v", actionRes.Code, actionRes.Body.String(), composeCalls)
	}

	removeReq := httptest.NewRequest(http.MethodDelete, "/api/apps/demo-stack/stack", nil)
	removeReq.SetPathValue("id", "demo-stack")
	removeRes := httptest.NewRecorder()
	apps.stackRemoveHandler(removeRes, removeReq)
	if removeRes.Code != http.StatusOK || !reflect.DeepEqual(composeCalls[len(composeCalls)-1][len(composeCalls[len(composeCalls)-1])-2:], []string{"down", "--remove-orphans"}) {
		t.Fatalf("stack removal returned %d %s; commands = %#v", removeRes.Code, removeRes.Body.String(), composeCalls)
	}
}
