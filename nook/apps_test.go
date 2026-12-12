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
	apps := newApps(Config{DataDir: dataDir, FilesRoot: filesRoot}, &Docker{client: dockerTestClient(t, server)})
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

func TestBuiltinCatalogIncludesLinuxServerApps(t *testing.T) {
	apps := newApps(Config{}, nil)
	byID := map[string]App{}
	for _, app := range apps.catalog() {
		byID[app.ID] = app
	}
	if len(byID) != 274 {
		t.Fatalf("builtin catalog has %d apps, want 274", len(byID))
	}
	jellyfin, ok := byID["jellyfin"]
	if !ok || jellyfin.Image != "linuxserver/jellyfin:latest" ||
		jellyfin.IconURL != "https://cdn.jsdelivr.net/gh/IceWhaleTech/CasaOS-AppStore@main/Apps/Jellyfin/icon.png" ||
		jellyfin.CPUShares != 1024 || jellyfin.RestartPolicy != "always" {
		t.Fatalf("LinuxServer Jellyfin entry = %#v", jellyfin)
	}
	for _, id := range []string{
		"2fauth", "actual-server", "adguard-home", "appsmith", "baserow", "codex-docs",
		"dashy", "focalboard", "gluetun", "it-tools", "jellyseerr", "mailpit", "mind",
		"mumble-server", "myspeed", "ntfysh", "octoprint", "pihole-unbound", "pihole",
		"pingvin-share", "playitgg", "tp-link-omada-controller",
	} {
		app, ok := byID[id]
		if !ok {
			t.Errorf("BigBear app %q is missing", id)
			continue
		}
		if err := validateAppSettings(app); err != nil {
			t.Errorf("BigBear app %q is invalid: %v", id, err)
		}
		switch id {
		case "gluetun", "mumble-server":
			if app.WebUI != "" {
				t.Errorf("BigBear app %q has a non-HTTP service port exposed as Web UI: %q", id, app.WebUI)
			}
		case "tp-link-omada-controller":
			if app.WebUI != "http://{host}:8088/" {
				t.Errorf("BigBear app %q Web UI = %q, want host-network port 8088", id, app.WebUI)
			}
		}
	}
	for _, id := range []string{"pihole", "pihole-unbound"} {
		if _, ok := byID[id].Env["WEBPASSWORD"]; ok {
			t.Errorf("Pi-hole catalog entry %q must not ship a fixed web password", id)
		}
	}
}
