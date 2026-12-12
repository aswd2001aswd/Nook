package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"math"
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
	Schema        int               `json:"schema"`
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	Description   string            `json:"description"`
	Icon          string            `json:"icon"`
	Image         string            `json:"image"`
	Ports         []PortMap         `json:"ports"`
	Volumes       []VolumeMap       `json:"volumes"`
	Env           map[string]string `json:"env"`
	CPULimit      float64           `json:"cpu_limit"`
	MemoryLimitMB int64             `json:"memory_limit_mb"`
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
	Image         string            `json:"image"`
	Ports         []PortMap         `json:"ports"`
	Volumes       []VolumeMap       `json:"volumes"`
	Env           map[string]string `json:"env"`
	CPULimit      float64           `json:"cpu_limit"`
	MemoryLimitMB int64             `json:"memory_limit_mb"`
}

type Apps struct {
	cfg    Config
	docker *Docker
	mu     sync.Mutex
	jobsMu sync.RWMutex
	jobs   map[string]*appInstallJob
}

func newApps(cfg Config, d *Docker) *Apps {
	return &Apps{cfg: cfg, docker: d, jobs: map[string]*appInstallJob{}}
}

type appInstallJob struct {
	mu       sync.RWMutex
	status   string
	phase    string
	progress int
	logs     []string
	err      string
	warning  string
}

const (
	maxInstallLogLines     = 100
	maxInstallLogLineBytes = 2048
)

type appInstallStatus struct {
	Status   string   `json:"status"`
	Phase    string   `json:"phase"`
	Progress int      `json:"progress"`
	Logs     []string `json:"logs"`
	Error    string   `json:"error,omitempty"`
	Warning  string   `json:"warning,omitempty"`
}

func newAppInstallJob() *appInstallJob {
	return &appInstallJob{
		status: "running", phase: "Preparing installation",
		logs: []string{"Installation queued."},
	}
}

func (j *appInstallJob) update(phase string, progress int) {
	j.mu.Lock()
	j.phase = phase
	if progress > j.progress {
		j.progress = progress
	}
	j.mu.Unlock()
}

func (j *appInstallJob) addLog(line string) {
	j.mu.Lock()
	j.logs = appendInstallLog(j.logs, line)
	j.mu.Unlock()
}

func appendInstallLog(logs []string, line string) []string {
	if len(line) > maxInstallLogLineBytes {
		line = line[:maxInstallLogLineBytes] + "..."
	}
	logs = append(logs, line)
	if len(logs) > maxInstallLogLines {
		logs = append([]string(nil), logs[len(logs)-maxInstallLogLines:]...)
	}
	return logs
}

func (j *appInstallJob) complete(warning string) {
	j.mu.Lock()
	j.status, j.phase, j.progress, j.warning = "completed", "Installation complete", 100, warning
	j.logs = appendInstallLog(j.logs, "Installation complete.")
	j.mu.Unlock()
}

func (j *appInstallJob) fail(err error) {
	j.mu.Lock()
	j.status, j.phase = "failed", "Installation failed"
	j.logs = appendInstallLog(j.logs, "Error: "+err.Error())
	j.err = j.logs[len(j.logs)-1]
	j.mu.Unlock()
}

func (j *appInstallJob) snapshot() appInstallStatus {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return appInstallStatus{
		Status: j.status, Phase: j.phase, Progress: j.progress,
		Logs: append([]string{}, j.logs...), Error: j.err, Warning: j.warning,
	}
}

func (j *appInstallJob) isRunning() bool {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.status == "running"
}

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
		CPULimit: app.CPULimit, MemoryLimitMB: app.MemoryLimitMB,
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
	app.CPULimit = settings.CPULimit
	app.MemoryLimitMB = settings.MemoryLimitMB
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
	a.jobsMu.RLock()
	current := a.jobs[id]
	a.jobsMu.RUnlock()
	if current != nil && current.isRunning() {
		writeErr(w, http.StatusConflict, "This app is already installing.")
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
	overrides, err := a.readOverrides()
	a.mu.Unlock()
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

	a.jobsMu.Lock()
	if current := a.jobs[id]; current != nil && current.isRunning() {
		a.jobsMu.Unlock()
		writeErr(w, http.StatusConflict, "This app is already installing.")
		return
	}
	job := newAppInstallJob()
	a.jobs[id] = job
	a.jobsMu.Unlock()

	go a.runInstallJob(id, &candidate, settings, job)
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "running"})
}

func (a *Apps) installStatusHandler(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !idRe.MatchString(id) {
		writeErr(w, http.StatusBadRequest, "Invalid app.")
		return
	}
	a.jobsMu.RLock()
	job := a.jobs[id]
	a.jobsMu.RUnlock()
	if job == nil {
		writeErr(w, http.StatusNotFound, "No installation progress is available for this app.")
		return
	}
	writeJSON(w, http.StatusOK, job.snapshot())
}

func (a *Apps) runInstallJob(id string, candidate *App, settings AppSettings, job *appInstallJob) {
	a.mu.Lock()
	defer a.mu.Unlock()

	job.update("Checking current installation", 2)
	overrides, err := a.readOverrides()
	if err != nil {
		job.fail(err)
		return
	}
	containers, err := a.docker.list()
	if err != nil {
		job.fail(err)
		return
	}
	var old *Container
	for i := range containers {
		if containers[i].App == id {
			if old != nil {
				job.fail(errors.New("More than one container is labeled for this app. Remove the duplicate before editing it."))
				return
			}
			old = &containers[i]
		}
	}

	oldOverrides, oldExists := overrides[id]
	overrides[id] = settings
	if err := a.writeOverrides(overrides); err != nil {
		job.fail(fmt.Errorf("Could not save app settings: %w", err))
		return
	}

	job.update("Starting installation", 5)
	var warning string
	if old == nil {
		err = a.installWithJob(candidate, job)
	} else {
		warning, err = a.redeployWithJob(candidate, *old, job)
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
		job.fail(err)
		return
	}
	if warning != "" {
		job.addLog(warning)
	}
	job.complete(warning)
}

func validateAppSettings(app App) error {
	if !appImageRe.MatchString(app.Image) {
		return errors.New("Enter a valid container image reference.")
	}
	if math.IsNaN(app.CPULimit) || math.IsInf(app.CPULimit, 0) || app.CPULimit < 0 || app.CPULimit > 1024 ||
		(app.CPULimit > 0 && app.CPULimit < 0.01) {
		return errors.New("CPU limit must be 0 (unlimited) or between 0.01 and 1024 cores.")
	}
	if app.MemoryLimitMB < 0 || app.MemoryLimitMB > 1<<20 || (app.MemoryLimitMB > 0 && app.MemoryLimitMB < 6) {
		return errors.New("RAM limit must be 0 (unlimited) or between 6 and 1048576 MiB.")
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
	return a.installWithJob(app, nil)
}

func (a *Apps) installWithJob(app *App, job *appInstallJob) error {
	if err := a.pullImage(app.Image, job); err != nil {
		return err
	}
	if job != nil {
		job.update("Creating container", 92)
		job.addLog("Creating container.")
	}
	id, err := a.createContainer(app, "nook-"+app.ID)
	if err != nil {
		return err
	}
	if job != nil {
		job.update("Starting container", 97)
		job.addLog("Starting container.")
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

func (a *Apps) pullImage(image string, job *appInstallJob) error {
	name, tag := splitImage(image)
	query := url.Values{"fromImage": {name}}
	if tag != "" {
		query.Set("tag", tag)
	}
	if job != nil {
		job.update("Pulling image", 5)
		job.addLog("Pulling image " + image + ".")
	}
	resp, err := a.docker.do("POST", "/images/create?"+query.Encode(), nil)
	if err != nil {
		return fmt.Errorf("Docker is not reachable. Check that it is running and that Nook can read %s.", a.docker.sock)
	}
	type layerProgress struct {
		current uint64
		total   uint64
		done    bool
	}
	type pullEvent struct {
		Status         string `json:"status"`
		ID             string `json:"id"`
		Progress       string `json:"progress"`
		ProgressDetail struct {
			Current uint64 `json:"current"`
			Total   uint64 `json:"total"`
		} `json:"progressDetail"`
		Error       string `json:"error"`
		ErrorDetail struct {
			Message string `json:"message"`
		} `json:"errorDetail"`
	}
	layers := map[string]layerProgress{}
	var pullError string
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		var event pullEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			if job != nil {
				job.addLog(line)
			}
			continue
		}
		if event.Status != "" {
			message := event.Status
			if event.ID != "" {
				message = event.ID + ": " + message
			}
			if event.Progress != "" {
				message += " " + event.Progress
			}
			if job != nil {
				job.addLog(message)
			}
		}
		if event.ErrorDetail.Message != "" {
			pullError = event.ErrorDetail.Message
		} else if event.Error != "" {
			pullError = event.Error
		}
		if event.ID != "" {
			layer := layers[event.ID]
			if event.ProgressDetail.Total > 0 {
				layer.total = event.ProgressDetail.Total
				layer.current = event.ProgressDetail.Current
			}
			if event.Status == "Pull complete" || event.Status == "Already exists" {
				layer.done = true
			}
			if layer.done && layer.total > 0 {
				layer.current = layer.total
			}
			layers[event.ID] = layer
			var currentBytes, totalBytes float64
			for _, progress := range layers {
				currentBytes += float64(progress.current)
				totalBytes += float64(progress.total)
			}
			if job != nil && totalBytes > 0 {
				progress := 5 + int(84*currentBytes/totalBytes)
				job.update("Pulling image", progress)
			}
		}
	}
	readErr := scanner.Err()
	closeErr := resp.Body.Close()
	if readErr != nil {
		return fmt.Errorf("Could not read the image download response: %w", readErr)
	}
	if closeErr != nil {
		return fmt.Errorf("Could not close the image download response: %w", closeErr)
	}
	if resp.StatusCode >= 300 || pullError != "" {
		if pullError != "" {
			return fmt.Errorf("Could not download image %s: %s", image, pullError)
		}
		return fmt.Errorf("Could not download image %s.", image)
	}
	if job != nil {
		job.update("Image downloaded", 90)
		job.addLog("Image download complete.")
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
	hostConfig := map[string]any{
		"PortBindings":  bindings,
		"Binds":         binds,
		"RestartPolicy": map[string]string{"Name": "unless-stopped"},
	}
	if app.CPULimit > 0 {
		hostConfig["NanoCpus"] = int64(math.Round(app.CPULimit * 1_000_000_000))
	}
	if app.MemoryLimitMB > 0 {
		hostConfig["Memory"] = app.MemoryLimitMB * 1024 * 1024
	}
	spec := map[string]any{
		"Image":        app.Image,
		"Env":          env,
		"Labels":       map[string]string{"nook.app": app.ID},
		"ExposedPorts": exposed,
		"HostConfig":   hostConfig,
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
	return a.redeployWithJob(app, old, nil)
}

func (a *Apps) redeployWithJob(app *App, old Container, job *appInstallJob) (string, error) {
	if err := a.pullImage(app.Image, job); err != nil {
		return "", err
	}
	tempName := fmt.Sprintf("nook-%s-update-%x", app.ID, time.Now().UnixNano())
	if job != nil {
		job.update("Creating replacement container", 92)
		job.addLog("Creating replacement container.")
	}
	newID, err := a.createContainer(app, tempName)
	if err != nil {
		return "", err
	}
	oldWasRunning := old.State == "running"
	if oldWasRunning {
		if job != nil {
			job.update("Stopping previous container", 94)
			job.addLog("Stopping previous container.")
		}
		if err := a.docker.call("POST", "/containers/"+old.ID+"/stop", nil, nil); err != nil {
			return "", a.rollbackRedeploy(newID, old, false, fmt.Errorf("Could not stop the existing app: %w", err))
		}
	}
	if job != nil {
		job.update("Starting replacement container", 97)
		job.addLog("Starting replacement container.")
	}
	if err := a.docker.call("POST", "/containers/"+newID+"/start", nil, nil); err != nil {
		return "", a.rollbackRedeploy(newID, old, oldWasRunning, fmt.Errorf("Could not start the edited app: %w", err))
	}
	if job != nil {
		job.update("Removing previous container", 99)
		job.addLog("Removing previous container.")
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
