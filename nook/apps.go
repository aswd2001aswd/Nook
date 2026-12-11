package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// App is a store entry. The format is versioned so it can grow without breaking old files.
type App struct {
	Schema      int               `json:"schema"`
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Icon        string            `json:"icon"`
	Image       string            `json:"image"`
	Ports       []PortMap         `json:"ports"`
	Volumes     []VolumeMap       `json:"volumes"`
	Env         map[string]string `json:"env"`
}

type PortMap struct {
	Host      int `json:"host"`
	Container int `json:"container"`
}

type VolumeMap struct {
	Host      string `json:"host"` // "{data}" expands to this app's data folder
	Container string `json:"container"`
}

type AppSettings struct {
	Image   string            `json:"image"`
	Ports   []PortMap         `json:"ports"`
	Volumes []VolumeMap       `json:"volumes"`
	Env     map[string]string `json:"env"`
}

type Apps struct {
	cfg    Config
	docker *Docker
	mu     sync.Mutex
}

func newApps(cfg Config, d *Docker) *Apps { return &Apps{cfg: cfg, docker: d} }

var (
	appImageRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,254}$`)
	envKeyRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

func (a *Apps) catalog() []App {
	byID := map[string]App{}
	load := func(name string, b []byte) {
		var app App
		if err := json.Unmarshal(b, &app); err != nil || !idRe.MatchString(app.ID) || app.Image == "" {
			return
		}
		byID[app.ID] = app
	}
	entries, _ := builtinApps.ReadDir("apps")
	for _, e := range entries {
		if b, err := builtinApps.ReadFile("apps/" + e.Name()); err == nil {
			load(e.Name(), b)
		}
	}
	if a.cfg.AppsDir != "" {
		files, _ := filepath.Glob(filepath.Join(a.cfg.AppsDir, "*.json"))
		for _, f := range files {
			if b, err := os.ReadFile(f); err == nil {
				load(f, b)
			}
		}
	}
	out := make([]App, 0, len(byID))
	for _, v := range byID {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (a *Apps) listHandler(w http.ResponseWriter, r *http.Request) {
	overrides, err := a.readOverrides()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	containers, err := a.docker.list()
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	type row struct {
		App
		Installed bool `json:"installed"`
	}
	rows := []row{}
	for _, app := range a.catalog() {
		if settings, ok := overrides[app.ID]; ok {
			applyAppSettings(&app, settings)
			if err := validateAppSettings(app); err != nil {
				writeErr(w, http.StatusInternalServerError, fmt.Sprintf("Saved settings for %s are invalid: %v", app.Name, err))
				return
			}
		}
		installed := false
		for _, c := range containers {
			if c.App == app.ID {
				installed = true
				break
			}
		}
		rows = append(rows, row{app, installed})
	}
	writeJSON(w, 200, rows)
}

func (a *Apps) overridesPath() string {
	return filepath.Join(a.cfg.DataDir, "app-overrides.json")
}

func (a *Apps) readOverrides() (map[string]AppSettings, error) {
	b, err := os.ReadFile(a.overridesPath())
	if os.IsNotExist(err) {
		return map[string]AppSettings{}, nil
	}
	if err != nil {
		return nil, err
	}
	var overrides map[string]AppSettings
	if err := json.Unmarshal(b, &overrides); err != nil {
		return nil, fmt.Errorf("Could not read app settings: %w", err)
	}
	if overrides == nil {
		overrides = map[string]AppSettings{}
	}
	return overrides, nil
}

func (a *Apps) writeOverrides(overrides map[string]AppSettings) error {
	b, err := json.MarshalIndent(overrides, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(a.overridesPath(), b, 0o600)
}

func appSettings(app App) AppSettings {
	settings := AppSettings{
		Image: app.Image, Ports: append([]PortMap(nil), app.Ports...),
		Volumes: append([]VolumeMap(nil), app.Volumes...), Env: map[string]string{},
	}
	for k, v := range app.Env {
		settings.Env[k] = v
	}
	return settings
}

func applyAppSettings(app *App, settings AppSettings) {
	app.Image = settings.Image
	app.Ports = append([]PortMap(nil), settings.Ports...)
	app.Volumes = append([]VolumeMap(nil), settings.Volumes...)
	app.Env = map[string]string{}
	for k, v := range settings.Env {
		app.Env[k] = v
	}
}

func (a *Apps) installHandler(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !idRe.MatchString(id) {
		writeErr(w, http.StatusBadRequest, "Invalid app.")
		return
	}
	var base *App
	for _, app := range a.catalog() {
		if app.ID == id {
			appCopy := app
			base = &appCopy
			break
		}
	}
	if base == nil {
		writeErr(w, http.StatusNotFound, "That app is not in the store.")
		return
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	overrides, err := a.readOverrides()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	settings, exists := overrides[id]
	if !exists {
		settings = appSettings(*base)
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		if !decodeJSON(w, r, &settings, 1<<20) {
			return
		}
	}
	candidate := *base
	applyAppSettings(&candidate, settings)
	if err := validateAppSettings(candidate); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	containers, err := a.docker.list()
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	var old *Container
	for i := range containers {
		if containers[i].App == id {
			if old != nil {
				writeErr(w, http.StatusConflict, "More than one container is labeled for this app. Remove the duplicate before editing it.")
				return
			}
			old = &containers[i]
		}
	}

	oldOverrides, oldExists := overrides[id]
	overrides[id] = settings
	if err := a.writeOverrides(overrides); err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not save app settings: "+err.Error())
		return
	}

	var warning string
	if old == nil {
		err = a.install(&candidate)
	} else {
		warning, err = a.redeploy(&candidate, *old)
	}
	if err != nil {
		if oldExists {
			overrides[id] = oldOverrides
		} else {
			delete(overrides, id)
		}
		if rollbackErr := a.writeOverrides(overrides); rollbackErr != nil {
			err = fmt.Errorf("%w (could not restore saved settings: %v)", err, rollbackErr)
		}
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "warning": warning})
}

func validateAppSettings(app App) error {
	if !appImageRe.MatchString(app.Image) {
		return errors.New("Enter a valid container image reference.")
	}
	if len(app.Ports) > 64 || len(app.Volumes) > 64 || len(app.Env) > 128 {
		return errors.New("App settings exceed the allowed number of ports, volumes, or environment variables.")
	}
	hosts, containers := map[int]bool{}, map[int]bool{}
	for _, port := range app.Ports {
		if port.Host < 0 || port.Host > 65535 || port.Container < 1 || port.Container > 65535 {
			return errors.New("Port numbers must be between 1 and 65535; host port 0 selects a random port.")
		}
		if port.Host != 0 && hosts[port.Host] || containers[port.Container] {
			return errors.New("Host and container port mappings must be unique.")
		}
		hosts[port.Host], containers[port.Container] = true, true
	}
	volumeTargets := map[string]bool{}
	for _, volume := range app.Volumes {
		if volume.Host != "{data}" && !strings.HasPrefix(volume.Host, "{data}/") {
			return errors.New("Host volume paths must use {data} so app files remain in Files / Data.")
		}
		remainder := strings.TrimLeft(strings.TrimPrefix(volume.Host, "{data}"), "/")
		if strings.Contains(remainder, "{data}") {
			return errors.New("Host volume paths may use {data} only once.")
		}
		base := filepath.Join("Data", app.ID)
		hostPath := filepath.Clean(filepath.Join(base, remainder))
		if hostPath != base && !strings.HasPrefix(hostPath, base+string(filepath.Separator)) {
			return errors.New("Host volume paths cannot escape the app's Data folder.")
		}
		target := filepath.Clean(volume.Container)
		if !filepath.IsAbs(volume.Container) || strings.ContainsAny(volume.Container, ":\x00") || target == "/" {
			return errors.New("Container volume paths must be absolute paths other than /.")
		}
		if volumeTargets[target] {
			return errors.New("Container volume targets must be unique.")
		}
		volumeTargets[target] = true
	}
	for key, value := range app.Env {
		if !envKeyRe.MatchString(key) || len(key) > 128 || len(value) > 4096 || strings.ContainsAny(value, "\r\n\x00") {
			return errors.New("Environment variables must have valid names and values.")
		}
	}
	return nil
}

func splitImage(img string) (name, tag string) {
	if strings.Contains(img, "@") {
		return img, ""
	}
	slash := strings.LastIndex(img, "/")
	if colon := strings.LastIndex(img, ":"); colon > slash {
		return img[:colon], img[colon+1:]
	}
	return img, "latest"
}

func (a *Apps) install(app *App) error {
	if err := a.pullImage(app.Image); err != nil {
		return err
	}
	id, err := a.createContainer(app, "nook-"+app.ID)
	if err != nil {
		return err
	}
	if err := a.docker.call("POST", "/containers/"+id+"/start", nil, nil); err != nil {
		cleanupErr := a.removeContainer(id)
		if cleanupErr != nil {
			return fmt.Errorf("%w (could not remove failed container: %v)", err, cleanupErr)
		}
		return err
	}
	return nil
}

func (a *Apps) pullImage(image string) error {
	name, tag := splitImage(image)
	query := url.Values{"fromImage": {name}}
	if tag != "" {
		query.Set("tag", tag)
	}
	resp, err := a.docker.do("POST", "/images/create?"+query.Encode(), nil)
	if err != nil {
		return fmt.Errorf("Docker is not reachable. Check that it is running and that Nook can read %s.", a.docker.sock)
	}
	stream, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if readErr != nil {
		return fmt.Errorf("Could not read the image download response: %w", readErr)
	}
	if closeErr != nil {
		return fmt.Errorf("Could not close the image download response: %w", closeErr)
	}
	if resp.StatusCode >= 300 || strings.Contains(string(stream), `"errorDetail"`) {
		return fmt.Errorf("Could not download image %s.", image)
	}
	return nil
}

func (a *Apps) createContainer(app *App, name string) (string, error) {
	dataDir := filepath.Join(a.cfg.FilesRoot, "Data", app.ID)
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return "", fmt.Errorf("Could not create app data folder %s: %w", dataDir, err)
	}
	exposed := map[string]struct{}{}
	bindings := map[string][]map[string]string{}
	for _, p := range app.Ports {
		key := fmt.Sprintf("%d/tcp", p.Container)
		exposed[key] = struct{}{}
		bindings[key] = []map[string]string{{"HostPort": fmt.Sprint(p.Host)}}
	}
	binds := []string{}
	for _, v := range app.Volumes {
		host := strings.ReplaceAll(v.Host, "{data}", dataDir)
		if !filepath.IsAbs(host) || strings.ContainsAny(v.Container, ":\x00") {
			return "", fmt.Errorf("App %s has an invalid volume definition.", app.Name)
		}
		if err := os.MkdirAll(host, 0o755); err != nil {
			return "", fmt.Errorf("Could not create app data folder %s: %w", host, err)
		}
		binds = append(binds, host+":"+v.Container)
	}
	env := []string{}
	keys := make([]string, 0, len(app.Env))
	for key := range app.Env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := app.Env[k]
		env = append(env, k+"="+v)
	}
	spec := map[string]any{
		"Image":        app.Image,
		"Env":          env,
		"Labels":       map[string]string{"nook.app": app.ID},
		"ExposedPorts": exposed,
		"HostConfig": map[string]any{
			"PortBindings":  bindings,
			"Binds":         binds,
			"RestartPolicy": map[string]string{"Name": "unless-stopped"},
		},
	}

	var created struct{ Id string }
	if err := a.docker.call("POST", "/containers/create?name="+url.QueryEscape(name), spec, &created); err != nil {
		return "", err
	}
	if created.Id == "" {
		return "", errors.New("Docker created a container without returning its ID.")
	}
	return created.Id, nil
}

func (a *Apps) redeploy(app *App, old Container) (string, error) {
	if err := a.pullImage(app.Image); err != nil {
		return "", err
	}
	tempName := fmt.Sprintf("nook-%s-update-%x", app.ID, time.Now().UnixNano())
	newID, err := a.createContainer(app, tempName)
	if err != nil {
		return "", err
	}
	oldWasRunning := old.State == "running"
	if oldWasRunning {
		if err := a.docker.call("POST", "/containers/"+old.ID+"/stop", nil, nil); err != nil {
			return "", a.rollbackRedeploy(newID, old, false, fmt.Errorf("Could not stop the existing app: %w", err))
		}
	}
	if err := a.docker.call("POST", "/containers/"+newID+"/start", nil, nil); err != nil {
		return "", a.rollbackRedeploy(newID, old, oldWasRunning, fmt.Errorf("Could not start the edited app: %w", err))
	}
	if err := a.removeContainer(old.ID); err != nil {
		return "", a.rollbackRedeploy(newID, old, oldWasRunning, fmt.Errorf("Could not remove the previous app container: %w", err))
	}
	if err := a.docker.call("POST", "/containers/"+newID+"/rename?name="+url.QueryEscape("nook-"+app.ID), nil, nil); err != nil {
		return "The app is running with the new settings, but Docker could not restore its standard container name: " + err.Error(), nil
	}
	return "", nil
}

func (a *Apps) rollbackRedeploy(newID string, old Container, restartOld bool, cause error) error {
	var failures []error
	if err := a.removeContainer(newID); err != nil {
		failures = append(failures, err)
	}
	if restartOld {
		if err := a.docker.call("POST", "/containers/"+old.ID+"/start", nil, nil); err != nil {
			failures = append(failures, fmt.Errorf("could not restart the previous app: %w", err))
		}
	}
	if err := errors.Join(failures...); err != nil {
		return fmt.Errorf("%w (rollback also failed: %v)", cause, err)
	}
	return cause
}

func (a *Apps) removeContainer(id string) error {
	return a.docker.call("DELETE", "/containers/"+id+"?force=1", nil, nil)
}
