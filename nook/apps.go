package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"unicode"

	"gopkg.in/yaml.v3"
)

// App is a store entry loaded from a Compose file.
type App struct {
	Schema         int               `json:"schema"`
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	Description    string            `json:"description"`
	Icon           string            `json:"icon"`
	IconURL        string            `json:"icon_url,omitempty"`
	WebUI          string            `json:"web_ui,omitempty"`
	Image          string            `json:"image"`
	Network        string            `json:"network,omitempty"`
	Ports          []PortMap         `json:"ports"`
	Volumes        []VolumeMap       `json:"volumes"`
	Env            map[string]string `json:"env"`
	Devices        []DeviceMap       `json:"devices,omitempty"`
	Command        []string          `json:"command,omitempty"`
	Privileged     bool              `json:"privileged,omitempty"`
	CPUShares      int64             `json:"cpu_shares,omitempty"`
	MemoryLimitMB  int64             `json:"memory_limit_mb"`
	RestartPolicy  string            `json:"restart_policy,omitempty"`
	Capabilities   []string          `json:"cap_add,omitempty"`
	Hostname       string            `json:"hostname,omitempty"`
	Stack          bool              `json:"stack,omitempty"`
	ServiceCount   int               `json:"service_count,omitempty"`
	ComposeProject string            `json:"compose_project,omitempty"`
	SourceID       string            `json:"source_id,omitempty"`
	SourceName     string            `json:"source_name,omitempty"`
	Available      bool              `json:"available"`
	composeFile    []byte
	composeDir     string
}

type PortMap struct {
	Host      int    `json:"host"`
	Container int    `json:"container"`
	Protocol  string `json:"protocol,omitempty"`
}

type VolumeMap struct {
	Host      string `json:"host"` // "{data}" or CasaOS-style "/DATA" paths are resolved inside Files
	Container string `json:"container"`
}

type DeviceMap struct {
	Host        string `json:"host"`
	Container   string `json:"container"`
	Permissions string `json:"permissions,omitempty"`
}

type AppSettings struct {
	Name          *string           `json:"name,omitempty"`
	IconURL       *string           `json:"icon_url,omitempty"`
	WebUI         *string           `json:"web_ui,omitempty"`
	Image         string            `json:"image"`
	Network       *string           `json:"network,omitempty"`
	Ports         []PortMap         `json:"ports"`
	Volumes       []VolumeMap       `json:"volumes"`
	Env           map[string]string `json:"env"`
	Devices       []DeviceMap       `json:"devices"`
	Command       []string          `json:"command"`
	Privileged    *bool             `json:"privileged,omitempty"`
	CPUShares     *int64            `json:"cpu_shares,omitempty"`
	MemoryLimitMB int64             `json:"memory_limit_mb"`
	RestartPolicy *string           `json:"restart_policy,omitempty"`
	Capabilities  []string          `json:"cap_add"`
	Hostname      *string           `json:"hostname,omitempty"`
}

type Apps struct {
	cfg         Config
	docker      *Docker
	mu          sync.Mutex
	sourcesMu   sync.RWMutex
	jobsMu      sync.RWMutex
	jobs        map[string]*appInstallJob
	run         func(context.Context, string, string, ...string) (string, error)
	fetchSource func(context.Context, *url.URL) ([]byte, error)
}

func newApps(cfg Config, d *Docker) *Apps {
	return &Apps{cfg: cfg, docker: d, jobs: map[string]*appInstallJob{}, run: runProgram}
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
	appImageRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,254}$`)
	envKeyRe      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	dockerNameRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	capabilityRe  = regexp.MustCompile(`^(CAP_)?[A-Z0-9_]{1,63}$`)
	networkModeRe = regexp.MustCompile(`^container:[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
)

func appDataFolderName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." || len(name) > 255 ||
		strings.ContainsAny(name, "/\\:\x00") || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", errors.New("App name cannot be used as a safe data folder name.")
	}
	return name, nil
}

type appComposeFile struct {
	Nook     appComposeMetadata   `yaml:"x-nook"`
	Services map[string]yaml.Node `yaml:"services"`
}

type appComposeMetadata struct {
	ID            string `yaml:"id"`
	Name          string `yaml:"name"`
	Description   string `yaml:"description"`
	Icon          string `yaml:"icon"`
	IconURL       string `yaml:"icon_url"`
	WebUI         string `yaml:"web_ui"`
	MemoryLimitMB int64  `yaml:"memory_limit_mb"`
}

type appComposeService struct {
	Image        string             `yaml:"image"`
	Network      string             `yaml:"network_mode"`
	Ports        []appComposePort   `yaml:"ports"`
	Volumes      []appComposeVolume `yaml:"volumes"`
	Environment  map[string]string  `yaml:"environment"`
	Devices      []string           `yaml:"devices"`
	Command      []string           `yaml:"command"`
	Privileged   bool               `yaml:"privileged"`
	CPUShares    int64              `yaml:"cpu_shares"`
	Restart      string             `yaml:"restart"`
	Capabilities []string           `yaml:"cap_add"`
	Hostname     string             `yaml:"hostname"`
}

type appComposePort struct {
	Target    int    `yaml:"target"`
	Published int    `yaml:"published"`
	Protocol  string `yaml:"protocol"`
}

type appComposeVolume struct {
	Type   string `yaml:"type"`
	Source string `yaml:"source"`
	Target string `yaml:"target"`
}

func parseAppCompose(data []byte, directoryID string) (App, error) {
	var file appComposeFile
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&file); err != nil {
		return App{}, fmt.Errorf("decode Compose YAML: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return App{}, errors.New("Compose file must contain one YAML document")
		}
		return App{}, fmt.Errorf("decode Compose YAML: %w", err)
	}
	if len(file.Services) == 0 {
		return App{}, errors.New("Compose file must define at least one service")
	}
	id := file.Nook.ID
	if id == "" {
		id = directoryID
	}
	if id == "" && len(file.Services) == 1 {
		for serviceID := range file.Services {
			id = serviceID
		}
	}
	if !idRe.MatchString(id) || directoryID != "" && id != directoryID {
		return App{}, errors.New("Compose app must have a valid ID matching its folder name")
	}
	serviceIDs := make([]string, 0, len(file.Services))
	for serviceID := range file.Services {
		if !idRe.MatchString(serviceID) {
			return App{}, fmt.Errorf("Compose service %q has an invalid name", serviceID)
		}
		serviceIDs = append(serviceIDs, serviceID)
	}
	sort.Strings(serviceIDs)
	stack := len(serviceIDs) > 1
	var service appComposeService
	var firstImage string
	for index, serviceID := range serviceIDs {
		node := file.Services[serviceID]
		var details struct {
			Image string `yaml:"image"`
			Build any    `yaml:"build"`
		}
		if err := node.Decode(&details); err != nil {
			return App{}, fmt.Errorf("decode Compose service %q: %w", serviceID, err)
		}
		if details.Image == "" && details.Build == nil {
			return App{}, fmt.Errorf("Compose service %q must define image or build", serviceID)
		}
		if details.Build != nil {
			stack = true
		}
		if index == 0 {
			firstImage = details.Image
		}
		if len(serviceIDs) == 1 {
			if details.Image == "" {
				stack = true
				continue
			}
			if err := node.Decode(&service); err != nil {
				return App{}, fmt.Errorf("decode Compose service %q: %w", serviceID, err)
			}
		}
	}
	if stack && firstImage == "" {
		firstImage = "Compose stack"
	}
	app := App{
		Schema: 1, ID: id, Name: file.Nook.Name, Description: file.Nook.Description,
		Icon: file.Nook.Icon, IconURL: file.Nook.IconURL, WebUI: file.Nook.WebUI,
		Image: firstImage, Network: service.Network, Env: service.Environment,
		Command: service.Command, Privileged: service.Privileged, CPUShares: service.CPUShares,
		MemoryLimitMB: file.Nook.MemoryLimitMB, RestartPolicy: service.Restart,
		Capabilities: service.Capabilities, Hostname: service.Hostname,
		Ports: []PortMap{}, Volumes: []VolumeMap{}, Devices: []DeviceMap{},
	}
	if stack {
		app.Stack = true
		app.ServiceCount = len(serviceIDs)
		app.ComposeProject = appComposeProject(id)
		app.composeFile = append([]byte(nil), data...)
	}
	if app.Name == "" {
		app.Name = id
	}
	if app.Icon == "" {
		app.Icon = "📦"
	}
	if _, err := appDataFolderName(app.Name); err != nil {
		return App{}, err
	}
	if err := validateAppURL(app.IconURL); err != nil {
		return App{}, err
	}
	if err := validateAppURL(app.WebUI); err != nil {
		return App{}, err
	}
	if app.Env == nil {
		app.Env = map[string]string{}
	}
	for _, port := range service.Ports {
		app.Ports = append(app.Ports, PortMap{
			Host: port.Published, Container: port.Target, Protocol: port.Protocol,
		})
	}
	for _, volume := range service.Volumes {
		if volume.Type != "bind" {
			return App{}, fmt.Errorf("volume %q must use bind type", volume.Target)
		}
		source := strings.Replace(volume.Source, "${NOOK_APP_DATA:-./data}", "{data}", 1)
		app.Volumes = append(app.Volumes, VolumeMap{Host: source, Container: volume.Target})
	}
	for _, device := range service.Devices {
		parts := strings.SplitN(device, ":", 3)
		if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
			return App{}, fmt.Errorf("device %q must use host:container[:permissions] syntax", device)
		}
		var permissions string
		if len(parts) == 3 {
			permissions = parts[2]
		}
		app.Devices = append(app.Devices, DeviceMap{
			Host: parts[0], Container: parts[1], Permissions: permissions,
		})
	}
	return app, nil
}

func appComposeProject(id string) string {
	slug := strings.ReplaceAll(strings.ToLower(id), ".", "-")
	project := "nook-" + slug
	if id == strings.ToLower(id) && !strings.Contains(id, ".") && len(project) <= 63 {
		return project
	}
	hash := sha256.Sum256([]byte(id))
	suffix := hex.EncodeToString(hash[:4])
	if len(slug) > 49 {
		slug = slug[:49]
	}
	return "nook-" + slug + "-" + suffix
}

func (a *Apps) catalog() ([]App, error) {
	byID := map[string]App{}
	load := func(name, directoryID, composeDir string, data []byte) error {
		app, err := parseAppCompose(data, directoryID)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		app.Available = true
		if app.Stack {
			app.composeDir = composeDir
		}
		byID[app.ID] = app
		return nil
	}
	if a.cfg.AppsDir != "" {
		entries, err := os.ReadDir(a.cfg.AppsDir)
		if err != nil {
			return nil, fmt.Errorf("read app directory: %w", err)
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			name := filepath.Join(a.cfg.AppsDir, entry.Name(), "docker.yml")
			data, err := os.ReadFile(name)
			if err != nil {
				return nil, fmt.Errorf("read app %s: %w", entry.Name(), err)
			}
			if err := load(name, entry.Name(), filepath.Join(a.cfg.AppsDir, entry.Name()), data); err != nil {
				return nil, err
			}
		}
	}
	sourceApps, err := a.sourceCatalogApps()
	if err != nil {
		return nil, err
	}
	for _, app := range sourceApps {
		if _, exists := byID[app.ID]; exists {
			return nil, fmt.Errorf("app ID %q is defined by more than one app source", app.ID)
		}
		byID[app.ID] = app
	}
	out := make([]App, 0, len(byID))
	for _, v := range byID {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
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
	catalog, err := a.catalog()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not load the app catalog: "+err.Error())
		return
	}
	for _, app := range catalog {
		if settings, ok := overrides[app.ID]; ok && !app.Stack {
			applyAppSettings(&app, settings)
			if err := validateAppSettings(app); err != nil {
				writeErr(w, http.StatusInternalServerError, fmt.Sprintf("Saved settings for %s are invalid: %v", app.Name, err))
				return
			}
		}
		installed := false
		for _, c := range containers {
			if c.App == app.ID || app.Stack && c.ComposeProject == app.ComposeProject {
				installed = true
				break
			}
		}
		if !app.Available && !installed {
			continue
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
		Name: stringPointer(app.Name), IconURL: stringPointer(app.IconURL), WebUI: stringPointer(app.WebUI),
		Image: app.Image, Network: stringPointer(app.Network), Ports: append([]PortMap(nil), app.Ports...),
		Volumes: append([]VolumeMap(nil), app.Volumes...), Env: map[string]string{},
		Devices: append([]DeviceMap{}, app.Devices...), Command: append([]string{}, app.Command...),
		Privileged: boolPointer(app.Privileged), CPUShares: int64Pointer(app.CPUShares),
		MemoryLimitMB: app.MemoryLimitMB, RestartPolicy: stringPointer(app.RestartPolicy),
		Capabilities: append([]string{}, app.Capabilities...), Hostname: stringPointer(app.Hostname),
	}
	for k, v := range app.Env {
		settings.Env[k] = v
	}
	return settings
}

func stringPointer(value string) *string { return &value }

func boolPointer(value bool) *bool { return &value }

func int64Pointer(value int64) *int64 { return &value }

func applyAppSettings(app *App, settings AppSettings) {
	if settings.Name != nil {
		app.Name = *settings.Name
	}
	if settings.IconURL != nil {
		app.IconURL = *settings.IconURL
	}
	if settings.WebUI != nil {
		app.WebUI = *settings.WebUI
	}
	app.Image = settings.Image
	if settings.Network != nil {
		app.Network = *settings.Network
	}
	app.Ports = append([]PortMap(nil), settings.Ports...)
	app.Volumes = append([]VolumeMap(nil), settings.Volumes...)
	if settings.Devices != nil {
		app.Devices = append([]DeviceMap(nil), settings.Devices...)
	}
	if settings.Command != nil {
		app.Command = append([]string(nil), settings.Command...)
	}
	if settings.Privileged != nil {
		app.Privileged = *settings.Privileged
	}
	if settings.CPUShares != nil {
		app.CPUShares = *settings.CPUShares
	}
	app.MemoryLimitMB = settings.MemoryLimitMB
	if settings.RestartPolicy != nil {
		app.RestartPolicy = *settings.RestartPolicy
	}
	if settings.Capabilities != nil {
		app.Capabilities = append([]string(nil), settings.Capabilities...)
	}
	if settings.Hostname != nil {
		app.Hostname = *settings.Hostname
	}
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
	catalog, err := a.catalog()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not load the app catalog: "+err.Error())
		return
	}
	for _, app := range catalog {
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
	if !base.Available {
		containers, err := a.docker.list()
		if err != nil {
			writeErr(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		installed := false
		for _, container := range containers {
			if container.App == base.ID || base.Stack && container.ComposeProject == base.ComposeProject {
				installed = true
				break
			}
		}
		if !installed {
			writeErr(w, http.StatusNotFound, "That app is not in the store.")
			return
		}
	}
	if base.Stack {
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			writeErr(w, http.StatusBadRequest, "Compose stacks are managed from their docker.yml file and do not accept single-container settings.")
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
		go a.runStackInstallJob(*base, job)
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "running"})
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
	if old != nil && old.AppDataFolder == "" {
		currentApp := *candidate
		catalog, err := a.catalog()
		if err != nil {
			job.fail(err)
			return
		}
		for _, app := range catalog {
			if app.ID == id {
				currentApp = app
				break
			}
		}
		if oldExists {
			applyAppSettings(&currentApp, oldOverrides)
		}
		old.AppDataFolder, err = appDataFolderName(currentApp.Name)
		if err != nil {
			job.fail(err)
			return
		}
	}
	if old != nil && old.AppDataFolder != "" {
		newFolder, folderErr := appDataFolderName(candidate.Name)
		if folderErr != nil {
			job.fail(folderErr)
			return
		}
		if old.AppDataFolder != newFolder {
			oldRoot := "/DATA/AppData/" + old.AppDataFolder
			newRoot := "/DATA/AppData/" + newFolder
			for i := range settings.Volumes {
				if settings.Volumes[i].Host == oldRoot {
					settings.Volumes[i].Host = newRoot
				} else if strings.HasPrefix(settings.Volumes[i].Host, oldRoot+"/") {
					settings.Volumes[i].Host = newRoot + strings.TrimPrefix(settings.Volumes[i].Host, oldRoot)
				}
			}
			candidate.Volumes = append([]VolumeMap(nil), settings.Volumes...)
		}
	}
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

func (a *Apps) stackDir(app App) string {
	return filepath.Join(a.cfg.DataDir, "compose", "apps", app.ComposeProject)
}

func (a *Apps) prepareStack(app App) (string, error) {
	if !app.Stack || !composeProjectRe.MatchString(app.ComposeProject) || len(app.composeFile) == 0 {
		return "", errors.New("Compose stack definition is invalid.")
	}
	dataFolder, err := appDataFolderName(app.Name)
	if err != nil {
		return "", err
	}
	dataRoot := filepath.Join(a.cfg.FilesRoot, "Data")
	if err := os.MkdirAll(dataRoot, 0o755); err != nil {
		return "", fmt.Errorf("Could not create app data folder: %w", err)
	}
	if _, err := ensureRealDirectory(dataRoot, 0o755); err != nil {
		return "", fmt.Errorf("Could not access app data folder %s: %w", dataRoot, err)
	}
	appDataDir := filepath.Join(dataRoot, dataFolder)
	if _, err := ensureRealDirectory(appDataDir, 0o755); err != nil {
		return "", fmt.Errorf("Could not create app data folder %s: %w", appDataDir, err)
	}
	absoluteAppDataDir, err := filepath.Abs(appDataDir)
	if err != nil {
		return "", fmt.Errorf("Could not resolve app data folder: %w", err)
	}

	composeRoot := filepath.Join(a.cfg.DataDir, "compose")
	appsRoot := filepath.Join(composeRoot, "apps")
	for _, dir := range []string{composeRoot, appsRoot} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", fmt.Errorf("Could not create Compose stack folder: %w", err)
		}
		if _, err := ensureRealDirectory(dir, 0o700); err != nil {
			return "", fmt.Errorf("Could not access Compose stack folder %s: %w", dir, err)
		}
	}
	dir := a.stackDir(app)
	if _, err := ensureRealDirectory(dir, 0o700); err != nil {
		return "", fmt.Errorf("Could not create Compose stack folder %s: %w", dir, err)
	}
	envValue := strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(absoluteAppDataDir)
	envFile := []byte("NOOK_APP_DATA='" + envValue + "'\n")
	if err := writeAtomic(filepath.Join(dir, "compose.yaml"), app.composeFile, 0o600); err != nil {
		return "", fmt.Errorf("Could not store Compose stack definition: %w", err)
	}
	if err := writeAtomic(filepath.Join(dir, ".env"), envFile, 0o600); err != nil {
		return "", fmt.Errorf("Could not store Compose stack environment: %w", err)
	}
	return dir, nil
}

func (a *Apps) runStackCompose(ctx context.Context, app App, args ...string) (string, error) {
	if !composeProjectRe.MatchString(app.ComposeProject) {
		return "", errors.New("Compose project name is invalid.")
	}
	dir := a.stackDir(app)
	composeFile, err := filepath.Abs(filepath.Join(dir, "compose.yaml"))
	if err != nil {
		return "", fmt.Errorf("Could not resolve Compose stack file: %w", err)
	}
	projectDir := dir
	if app.composeDir != "" {
		projectDir = app.composeDir
	}
	projectDir, err = filepath.Abs(projectDir)
	if err != nil {
		return "", fmt.Errorf("Could not resolve Compose project directory: %w", err)
	}
	composeArgs := []string{
		"compose", "--project-name", app.ComposeProject,
		"--project-directory", projectDir,
		"--file", composeFile,
	}
	if app.composeDir != "" {
		sourceEnv := filepath.Join(projectDir, ".env")
		if _, err := os.Stat(sourceEnv); err == nil {
			composeArgs = append(composeArgs, "--env-file", sourceEnv)
		} else if !os.IsNotExist(err) {
			return "", fmt.Errorf("Could not inspect app environment file: %w", err)
		}
	}
	composeArgs = append(composeArgs, "--env-file", filepath.Join(dir, ".env"))
	return a.run(ctx, "", "docker", append(composeArgs, args...)...)
}

func (a *Apps) runStackInstallJob(app App, job *appInstallJob) {
	a.mu.Lock()
	defer a.mu.Unlock()

	job.update("Checking current stack", 2)
	containers, err := a.docker.list()
	if err != nil {
		job.fail(err)
		return
	}
	existing := false
	for _, container := range containers {
		if container.ComposeProject == app.ComposeProject {
			existing = true
			break
		}
	}
	if _, err := a.prepareStack(app); err != nil {
		job.fail(err)
		return
	}

	run := func(phase string, progress int, args ...string) (string, error) {
		job.update(phase, progress)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		return a.runStackCompose(ctx, app, args...)
	}
	if _, err := run("Validating Compose stack", 5, "config", "--quiet"); err != nil {
		job.fail(fmt.Errorf("Compose validation failed: %w", err))
		return
	}
	job.addLog(fmt.Sprintf("Deploying %d-service Compose stack.", app.ServiceCount))
	output, err := run("Deploying stack", 10, "up", "--detach", "--remove-orphans", "--pull", "always", "--build")
	if err != nil {
		if !existing {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			_, cleanupErr := a.runStackCompose(ctx, app, "down", "--remove-orphans")
			cancel()
			if cleanupErr != nil {
				err = fmt.Errorf("%w (could not remove the partially deployed stack: %v)", err, cleanupErr)
			}
		}
		job.fail(fmt.Errorf("Compose stack deployment failed: %w", err))
		return
	}
	if output != "" {
		job.addLog(output)
	}
	job.complete("")
}

func (a *Apps) stackApp(id string) (App, error) {
	catalog, err := a.catalog()
	if err != nil {
		return App{}, err
	}
	for _, app := range catalog {
		if app.ID == id && app.Stack {
			return app, nil
		}
	}
	return App{}, os.ErrNotExist
}

func (a *Apps) stackActionHandler(w http.ResponseWriter, r *http.Request) {
	id, action := r.PathValue("id"), r.PathValue("action")
	if !idRe.MatchString(id) || action != "start" && action != "stop" && action != "restart" {
		writeErr(w, http.StatusBadRequest, "Invalid app or stack action.")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	app, err := a.stackApp(id)
	if errors.Is(err, os.ErrNotExist) {
		writeErr(w, http.StatusNotFound, "That app is not an installed stack.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not load the app catalog: "+err.Error())
		return
	}
	if _, err := os.Stat(filepath.Join(a.stackDir(app), "compose.yaml")); errors.Is(err, os.ErrNotExist) {
		writeErr(w, http.StatusNotFound, "That app stack has not been installed.")
		return
	} else if err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not inspect stored Compose stack: "+err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	args := []string{action}
	if action == "start" {
		args = []string{"up", "--detach", "--remove-orphans"}
	}
	output, err := a.runStackCompose(ctx, app, args...)
	if err != nil {
		writeErr(w, http.StatusBadGateway, fmt.Sprintf("Could not %s Compose stack: %v", action, err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "output": output})
}

func (a *Apps) stackRemoveHandler(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !idRe.MatchString(id) {
		writeErr(w, http.StatusBadRequest, "Invalid app.")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	app, err := a.stackApp(id)
	if errors.Is(err, os.ErrNotExist) {
		writeErr(w, http.StatusNotFound, "That app is not an installed stack.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not load the app catalog: "+err.Error())
		return
	}
	if _, err := os.Stat(filepath.Join(a.stackDir(app), "compose.yaml")); errors.Is(err, os.ErrNotExist) {
		writeErr(w, http.StatusNotFound, "That app stack has not been installed.")
		return
	} else if err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not inspect stored Compose stack: "+err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	output, err := a.runStackCompose(ctx, app, "down", "--remove-orphans")
	if err != nil {
		writeErr(w, http.StatusBadGateway, fmt.Sprintf("Could not remove Compose stack: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "output": output})
}

func appVolumePathParts(host string) (string, string, error) {
	if strings.ContainsAny(host, "\\:\x00") {
		return "", "", errors.New("Host volume path contains invalid characters.")
	}
	switch {
	case host == "{data}":
		return "app", "", nil
	case strings.HasPrefix(host, "{data}/"):
		return "app", strings.TrimPrefix(host, "{data}/"), nil
	case strings.HasPrefix(host, "/DATA/AppData/"):
		return "data", strings.TrimPrefix(host, "/DATA/AppData/"), nil
	case strings.HasPrefix(host, "/DATA/"):
		return "files", strings.TrimPrefix(host, "/DATA/"), nil
	default:
		return "", "", errors.New("Host volume paths must use {data} or a /DATA path.")
	}
}

func validateAppURL(value string) error {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	value = strings.ReplaceAll(strings.TrimSpace(value), "{host}", "localhost")
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" || parsed.User != nil {
		return errors.New("Icon URL and Web UI must be valid HTTP or HTTPS URLs.")
	}
	return nil
}

func validateAppSettings(app App) error {
	if !appImageRe.MatchString(app.Image) {
		return errors.New("Enter a valid container image reference.")
	}
	dataFolderName, err := appDataFolderName(app.Name)
	if err != nil {
		return err
	}
	if err := validateAppURL(app.IconURL); err != nil {
		return err
	}
	if err := validateAppURL(app.WebUI); err != nil {
		return err
	}
	if app.Network != "" && !dockerNameRe.MatchString(app.Network) && !networkModeRe.MatchString(app.Network) {
		return errors.New("Enter a valid Docker network name or mode.")
	}
	if (app.Network == "host" || app.Network == "none" || strings.HasPrefix(app.Network, "container:")) && len(app.Ports) > 0 {
		return errors.New("Port publishing cannot be used with the host, none, or container network mode.")
	}
	if app.CPUShares != 0 && (app.CPUShares < 2 || app.CPUShares > 262144) {
		return errors.New("CPU shares must be 0 (default) or between 2 and 262144.")
	}
	if app.MemoryLimitMB < 0 || app.MemoryLimitMB > 1<<20 || (app.MemoryLimitMB > 0 && app.MemoryLimitMB < 6) {
		return errors.New("RAM limit must be 0 (unlimited) or between 6 and 1048576 MiB.")
	}
	if app.RestartPolicy != "" && app.RestartPolicy != "no" && app.RestartPolicy != "always" &&
		app.RestartPolicy != "unless-stopped" && app.RestartPolicy != "on-failure" {
		return errors.New("Choose a supported Docker restart policy.")
	}
	if app.Hostname != "" && !dockerNameRe.MatchString(app.Hostname) {
		return errors.New("Enter a valid container hostname.")
	}
	if len(app.Ports) > 64 || len(app.Volumes) > 64 || len(app.Env) > 128 ||
		len(app.Devices) > 32 || len(app.Command) > 128 || len(app.Capabilities) > 64 {
		return errors.New("App settings exceed the allowed number of ports, volumes, environment variables, devices, commands, or capabilities.")
	}
	hosts, containers := map[string]bool{}, map[string]bool{}
	for _, port := range app.Ports {
		protocol := strings.ToLower(port.Protocol)
		if protocol == "" {
			protocol = "tcp"
		}
		if protocol != "tcp" && protocol != "udp" {
			return errors.New("Port protocol must be TCP or UDP.")
		}
		if port.Host < 0 || port.Host > 65535 || port.Container < 1 || port.Container > 65535 {
			return errors.New("Port numbers must be between 1 and 65535; host port 0 selects a random port.")
		}
		hostKey := fmt.Sprintf("%s:%d", protocol, port.Host)
		containerKey := fmt.Sprintf("%s:%d", protocol, port.Container)
		if port.Host != 0 && hosts[hostKey] || containers[containerKey] {
			return errors.New("Host and container port mappings must be unique for each protocol.")
		}
		hosts[hostKey], containers[containerKey] = true, true
	}
	volumeTargets := map[string]bool{}
	for _, volume := range app.Volumes {
		scope, remainder, err := appVolumePathParts(volume.Host)
		if err != nil {
			return err
		}
		base := filepath.Join("Data", dataFolderName)
		if scope == "data" {
			base = "Data"
		} else if scope == "files" {
			base = "."
		}
		candidate := filepath.Clean(filepath.Join(base, filepath.FromSlash(remainder)))
		relative, err := filepath.Rel(base, candidate)
		if err != nil || relative == "." && scope != "app" ||
			relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
			return errors.New("Host volume paths cannot escape their Files data directory.")
		}
		target := filepath.Clean(volume.Container)
		if !filepath.IsAbs(volume.Container) || strings.ContainsAny(volume.Container, ":\\\x00") || target == "/" {
			return errors.New("Container volume paths must be absolute paths other than /.")
		}
		if volumeTargets[target] {
			return errors.New("Container volume targets must be unique.")
		}
		volumeTargets[target] = true
	}
	deviceHosts, deviceTargets := map[string]bool{}, map[string]bool{}
	for _, device := range app.Devices {
		if !filepath.IsAbs(device.Host) || !filepath.IsAbs(device.Container) ||
			strings.ContainsAny(device.Host+device.Container, "\x00") ||
			device.Permissions != "" && (len(device.Permissions) > 3 || strings.Trim(device.Permissions, "rwm") != "") {
			return errors.New("Devices need absolute host and container paths with valid r, w, or m permissions.")
		}
		if deviceHosts[device.Host] || deviceTargets[device.Container] {
			return errors.New("Device host paths and container paths must be unique.")
		}
		deviceHosts[device.Host], deviceTargets[device.Container] = true, true
	}
	for _, command := range app.Command {
		if len(command) > 4096 || strings.ContainsRune(command, '\x00') {
			return errors.New("Container command arguments must be 4096 characters or fewer.")
		}
	}
	for _, capability := range app.Capabilities {
		if !capabilityRe.MatchString(capability) {
			return errors.New("Container capabilities must use valid capability names such as NET_ADMIN.")
		}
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
	dataFolderName, err := appDataFolderName(app.Name)
	if err != nil {
		return "", err
	}
	dataDir := filepath.Join(a.cfg.FilesRoot, "Data", dataFolderName)
	dataRoot := filepath.Dir(dataDir)
	if _, err := ensureRealDirectory(dataRoot, 0o755); err != nil {
		return "", fmt.Errorf("Could not access app data folder %s: %w", dataRoot, err)
	}
	if _, err := ensureRealDirectory(dataDir, 0o755); err != nil {
		return "", fmt.Errorf("Could not create app data folder %s: %w", dataDir, err)
	}
	exposed := map[string]struct{}{}
	bindings := map[string][]map[string]string{}
	for _, p := range app.Ports {
		protocol := strings.ToLower(p.Protocol)
		if protocol == "" {
			protocol = "tcp"
		}
		key := fmt.Sprintf("%d/%s", p.Container, protocol)
		exposed[key] = struct{}{}
		bindings[key] = []map[string]string{{"HostPort": fmt.Sprint(p.Host)}}
	}
	binds := []string{}
	for _, v := range app.Volumes {
		host, err := a.resolveVolumeHost(v.Host, dataDir)
		if err != nil {
			return "", fmt.Errorf("App %s has an invalid volume definition: %w", app.Name, err)
		}
		if err := ensureAppMountDirectory(a.cfg.FilesRoot, host); err != nil {
			return "", fmt.Errorf("Could not create a safe mount folder %s: %w", host, err)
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
	restartPolicy := app.RestartPolicy
	if restartPolicy == "" {
		restartPolicy = "unless-stopped"
	}
	networkMode := app.Network
	if networkMode == "" {
		networkMode = "bridge"
	}
	hostConfig := map[string]any{
		"PortBindings":  bindings,
		"Binds":         binds,
		"RestartPolicy": map[string]string{"Name": restartPolicy},
		"NetworkMode":   networkMode,
		"Privileged":    app.Privileged,
		"Devices":       []map[string]string{},
		"CapAdd":        app.Capabilities,
	}
	if app.CPUShares > 0 {
		hostConfig["CpuShares"] = app.CPUShares
	}
	if app.MemoryLimitMB > 0 {
		hostConfig["Memory"] = app.MemoryLimitMB * 1024 * 1024
	}
	devices := make([]map[string]string, 0, len(app.Devices))
	for _, device := range app.Devices {
		item := map[string]string{"PathOnHost": device.Host, "PathInContainer": device.Container}
		if device.Permissions != "" {
			item["CgroupPermissions"] = device.Permissions
		}
		devices = append(devices, item)
	}
	hostConfig["Devices"] = devices
	spec := map[string]any{
		"Image":        app.Image,
		"Env":          env,
		"Labels":       map[string]string{"nook.app": app.ID, "nook.app-data-folder": dataFolderName},
		"ExposedPorts": exposed,
		"HostConfig":   hostConfig,
	}
	if len(app.Command) > 0 {
		spec["Cmd"] = app.Command
	}
	if app.Hostname != "" {
		spec["Hostname"] = app.Hostname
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

func ensureAppMountDirectory(root, path string) error {
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return err
	}
	relative, err := filepath.Rel(root, path)
	if err != nil || relative == "." || relative == ".." ||
		strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return errors.New("Mount path must be a child of Files.")
	}
	rootInfo, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return errors.New("Files root must be a real directory.")
	}
	current := root
	for _, part := range strings.Split(relative, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		if err := os.Mkdir(current, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		resolved, err := filepath.EvalSymlinks(current)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || resolved != current {
			return errors.New("Mount path must not contain symlinks.")
		}
	}
	return nil
}

func (a *Apps) resolveVolumeHost(host, appDataDir string) (string, error) {
	scope, remainder, err := appVolumePathParts(host)
	if err != nil {
		return "", err
	}
	base := appDataDir
	switch scope {
	case "data":
		base = filepath.Join(a.cfg.FilesRoot, "Data")
	case "files":
		base = a.cfg.FilesRoot
	}
	path := filepath.Clean(filepath.Join(base, filepath.FromSlash(remainder)))
	relative, err := filepath.Rel(base, path)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return "", errors.New("Host volume path escapes Files.")
	}
	return path, nil
}

func (a *Apps) redeploy(app *App, old Container) (string, error) {
	return a.redeployWithJob(app, old, nil)
}

func (a *Apps) redeployWithJob(app *App, old Container, job *appInstallJob) (string, error) {
	if err := a.pullImage(app.Image, job); err != nil {
		return "", err
	}
	restoreData, err := a.migrateAppData(*app, old.AppDataFolder)
	if err != nil {
		return "", err
	}
	tempName := fmt.Sprintf("nook-%s-update-%x", app.ID, time.Now().UnixNano())
	if job != nil {
		job.update("Creating replacement container", 92)
		job.addLog("Creating replacement container.")
	}
	newID, err := a.createContainer(app, tempName)
	if err != nil {
		return "", rollbackDataMigration(err, restoreData)
	}
	oldWasRunning := old.State == "running"
	if oldWasRunning {
		if job != nil {
			job.update("Stopping previous container", 94)
			job.addLog("Stopping previous container.")
		}
		if err := a.docker.call("POST", "/containers/"+old.ID+"/stop", nil, nil); err != nil {
			return "", a.rollbackRedeploy(newID, old, false, fmt.Errorf("Could not stop the existing app: %w", err), restoreData)
		}
	}
	if job != nil {
		job.update("Starting replacement container", 97)
		job.addLog("Starting replacement container.")
	}
	if err := a.docker.call("POST", "/containers/"+newID+"/start", nil, nil); err != nil {
		return "", a.rollbackRedeploy(newID, old, oldWasRunning, fmt.Errorf("Could not start the edited app: %w", err), restoreData)
	}
	if job != nil {
		job.update("Removing previous container", 99)
		job.addLog("Removing previous container.")
	}
	if err := a.removeContainer(old.ID); err != nil {
		return "", a.rollbackRedeploy(newID, old, oldWasRunning, fmt.Errorf("Could not remove the previous app container: %w", err), restoreData)
	}
	if err := a.docker.call("POST", "/containers/"+newID+"/rename?name="+url.QueryEscape("nook-"+app.ID), nil, nil); err != nil {
		return "The app is running with the new settings, but Docker could not restore its standard container name: " + err.Error(), nil
	}
	return "", nil
}

func (a *Apps) migrateLegacyAppData(app App) (func() error, error) {
	return a.migrateAppData(app, "")
}

func (a *Apps) migrateAppData(app App, oldFolderName string) (func() error, error) {
	folderName, err := appDataFolderName(app.Name)
	if err != nil {
		return nil, err
	}
	dataRoot := filepath.Join(a.cfg.FilesRoot, "Data")
	if _, err := ensureRealDirectory(dataRoot, 0o755); err != nil {
		return nil, fmt.Errorf("Could not access app data folder %s: %w", dataRoot, err)
	}
	sourceName := oldFolderName
	if sourceName == "" || sourceName == folderName {
		sourceName = app.ID
	}
	if sourceName != app.ID {
		if _, err := appDataFolderName(sourceName); err != nil {
			return nil, fmt.Errorf("Could not identify the previous app data folder: %w", err)
		}
	}
	sourceDir := filepath.Join(dataRoot, sourceName)
	appNameDir := filepath.Join(dataRoot, folderName)
	noRollback := func() error { return nil }
	if sourceDir == appNameDir {
		return noRollback, nil
	}
	sourceInfo, err := os.Lstat(sourceDir)
	if os.IsNotExist(err) && sourceName != app.ID {
		sourceName = app.ID
		sourceDir = filepath.Join(dataRoot, sourceName)
		sourceInfo, err = os.Lstat(sourceDir)
	}
	if os.IsNotExist(err) {
		return noRollback, nil
	}
	if err != nil {
		return nil, fmt.Errorf("Could not inspect previous app data folder %s: %w", sourceDir, err)
	}
	if !sourceInfo.IsDir() || sourceInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("Previous app data path %s is not a real directory.", sourceDir)
	}
	if _, err := os.Lstat(appNameDir); err == nil {
		return nil, fmt.Errorf("Both previous and new app data folders exist for %s; reconcile them before redeploying.", app.Name)
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("Could not inspect app data folder %s: %w", appNameDir, err)
	}
	if err := os.Rename(sourceDir, appNameDir); err != nil {
		return nil, fmt.Errorf("Could not migrate app data from %s to %s: %w", sourceDir, appNameDir, err)
	}
	return func() error {
		if _, err := os.Lstat(sourceDir); err == nil {
			return fmt.Errorf("previous app data folder %s already exists", sourceDir)
		} else if !os.IsNotExist(err) {
			return err
		}
		return os.Rename(appNameDir, sourceDir)
	}, nil
}

func rollbackDataMigration(cause error, restoreData func() error) error {
	if restoreData != nil {
		if err := restoreData(); err != nil {
			return fmt.Errorf("%w (could not restore legacy app data folder: %v)", cause, err)
		}
	}
	return cause
}

func (a *Apps) rollbackRedeploy(newID string, old Container, restartOld bool, cause error, restoreData func() error) error {
	var failures []error
	if err := a.removeContainer(newID); err != nil {
		return fmt.Errorf("%w (could not remove replacement container %s; app data remains in its app-name folder: %v)", cause, newID, err)
	}
	if restoreData != nil {
		if err := restoreData(); err != nil {
			return fmt.Errorf("%w (could not restore legacy app data folder: %v)", cause, err)
		}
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
