package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	maxAppSourceURLBytes     = 4096
	maxAppSourceArchiveBytes = 50 << 20
	maxAppSourceTotalBytes   = 128 << 20
	maxAppSourceComposeBytes = 2 << 20
	maxAppSourceEntries      = 5000
)

var appSourceSlugRe = regexp.MustCompile(`[^a-z0-9]+`)
var appSourceIDRe = regexp.MustCompile(`^[0-9a-f]{16}$`)
var nonPublicAppSourceNetworks = func() []*net.IPNet {
	ranges := []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24",
		"192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
		"240.0.0.0/4", "64:ff9b:1::/48", "100::/64", "2001::/23",
		"2001:db8::/32", "2002::/16", "fec0::/10",
	}
	networks := make([]*net.IPNet, 0, len(ranges))
	for _, block := range ranges {
		_, network, err := net.ParseCIDR(block)
		if err != nil {
			panic(err)
		}
		networks = append(networks, network)
	}
	return networks
}()

type appSource struct {
	ID     string   `json:"id"`
	URL    string   `json:"url"`
	Name   string   `json:"name"`
	AppIDs []string `json:"app_ids"`
	Active bool     `json:"active"`
}

type appSourceResponse struct {
	ID       string `json:"id"`
	URL      string `json:"url"`
	Name     string `json:"name"`
	AppCount int    `json:"app_count"`
}

type appSourceRequest struct {
	URL string `json:"url"`
}

type importedAppManifest struct {
	ID      string
	Compose []byte
	EnvFile []byte
}

func (a *Apps) appSourcesPath() string {
	return filepath.Join(a.cfg.DataDir, "app-sources.json")
}

func (a *Apps) appSourceDir(id string) string {
	return filepath.Join(a.cfg.DataDir, "app-sources", id)
}

func (a *Apps) readAppSources() ([]appSource, error) {
	data, err := os.ReadFile(a.appSourcesPath())
	if errors.Is(err, os.ErrNotExist) {
		return []appSource{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("Could not read app lists: %w", err)
	}
	var sources []appSource
	if err := json.Unmarshal(data, &sources); err != nil {
		return nil, fmt.Errorf("Could not read app lists: %w", err)
	}
	for _, source := range sources {
		if !appSourceIDRe.MatchString(source.ID) {
			return nil, errors.New("Could not read app lists: an app list ID is invalid.")
		}
		if _, err := validateAppSourceURL(source.URL); err != nil {
			return nil, errors.New("Could not read app lists: an app list URL is invalid.")
		}
	}
	return sources, nil
}

func (a *Apps) writeAppSources(sources []appSource) error {
	data, err := json.MarshalIndent(sources, "", "  ")
	if err != nil {
		return fmt.Errorf("Could not encode app lists: %w", err)
	}
	if err := os.MkdirAll(a.cfg.DataDir, 0o700); err != nil {
		return fmt.Errorf("Could not create app list settings folder: %w", err)
	}
	if err := writeAtomic(a.appSourcesPath(), data, 0o600); err != nil {
		return fmt.Errorf("Could not save app lists: %w", err)
	}
	return nil
}

func appSourceID(rawURL string) string {
	hash := sha256.Sum256([]byte(rawURL))
	return hex.EncodeToString(hash[:8])
}

func validateAppSourceURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if len(raw) == 0 || len(raw) > maxAppSourceURLBytes {
		return nil, errors.New("Enter an HTTPS URL for a ZIP app list.")
	}
	u, err := url.ParseRequestURI(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.Fragment != "" || u.Opaque != "" {
		return nil, errors.New("App list URLs must use HTTPS and cannot include credentials or fragments.")
	}
	if u.Port() != "" && u.Port() != "443" {
		return nil, errors.New("App list URLs must use the standard HTTPS port.")
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil && !isPublicIP(ip) {
		return nil, errors.New("App list URL must point to a public HTTPS host.")
	}
	return u, nil
}

func validatePublicHost(ctx context.Context, host string) error {
	if ip := net.ParseIP(host); ip != nil {
		if !isPublicIP(ip) {
			return errors.New("private or local hosts are not allowed")
		}
		return nil
	}
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("resolve app list host: %w", err)
	}
	if len(addresses) == 0 {
		return errors.New("app list host did not resolve")
	}
	for _, address := range addresses {
		if !isPublicIP(address.IP) {
			return errors.New("private or local hosts are not allowed")
		}
	}
	return nil
}

func isPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ipv4 := ip.To4(); ipv4 != nil {
		ip = ipv4
	}
	if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	for _, network := range nonPublicAppSourceNetworks {
		if network.Contains(ip) {
			return false
		}
	}
	return true
}

func appSourceHTTPClient() *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, errors.New("app list host did not resolve")
			}
			for _, ip := range ips {
				if !isPublicIP(ip.IP) {
					return nil, errors.New("app list host resolved to a private or local address")
				}
			}
			var lastErr error
			for _, ip := range ips {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
	}
	return &http.Client{
		Transport: transport,
		Timeout:   30 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 4 {
				return errors.New("too many redirects")
			}
			if _, err := validateAppSourceURL(req.URL.String()); err != nil {
				return errors.New("redirects must remain on public HTTPS URLs")
			}
			return validatePublicHost(req.Context(), req.URL.Hostname())
		},
	}
}

func fetchAppSourceArchive(ctx context.Context, sourceURL *url.URL) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceURL.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("Could not request app list: %w", err)
	}
	resp, err := appSourceHTTPClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("Could not download app list: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("App list server returned HTTP %d.", resp.StatusCode)
	}
	if resp.ContentLength > maxAppSourceArchiveBytes {
		return nil, errors.New("App list ZIP exceeds the 50 MiB download limit.")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAppSourceArchiveBytes+1))
	if err != nil {
		return nil, fmt.Errorf("Could not read app list: %w", err)
	}
	if len(data) > maxAppSourceArchiveBytes {
		return nil, errors.New("App list ZIP exceeds the 50 MiB download limit.")
	}
	return data, nil
}

func appSourceName(sourceURL *url.URL) string {
	name := path.Base(strings.TrimSuffix(sourceURL.Path, "/"))
	if name == "." || name == "/" || name == "" {
		return sourceURL.Hostname()
	}
	return strings.TrimSuffix(name, filepath.Ext(name))
}

func safeArchiveEntryName(name string) error {
	if strings.ContainsRune(name, '\x00') || strings.Contains(name, `\`) || path.IsAbs(name) {
		return errors.New("App list ZIP contains an unsafe file path.")
	}
	trimmed := strings.TrimSuffix(name, "/")
	if trimmed == "" || path.Clean(trimmed) != trimmed || trimmed == ".." ||
		strings.HasPrefix(trimmed, "../") {
		return errors.New("App list ZIP contains an unsafe file path.")
	}
	return nil
}

func parseAppSourceArchive(data []byte, sourceID string) ([]importedAppManifest, int, error) {
	if len(data) == 0 || len(data) > maxAppSourceArchiveBytes {
		return nil, 0, errors.New("App list ZIP is empty or exceeds the 50 MiB download limit.")
	}
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, 0, errors.New("App list is not a valid ZIP archive.")
	}
	if len(reader.File) > maxAppSourceEntries {
		return nil, 0, errors.New("App list ZIP contains too many files.")
	}
	var total uint64
	type candidate struct {
		file     *zip.File
		folder   string
		priority int
	}
	composeFiles := map[string]candidate{}
	envFiles := map[string]*zip.File{}
	for _, file := range reader.File {
		if err := safeArchiveEntryName(file.Name); err != nil {
			return nil, 0, err
		}
		if file.Mode()&os.ModeSymlink != 0 {
			return nil, 0, errors.New("App list ZIP cannot contain symbolic links.")
		}
		if file.UncompressedSize64 > maxAppSourceTotalBytes ||
			total > maxAppSourceTotalBytes-file.UncompressedSize64 {
			return nil, 0, errors.New("App list ZIP expands beyond the 128 MiB limit.")
		}
		total += file.UncompressedSize64
		if file.FileInfo().IsDir() {
			continue
		}
		parts := strings.Split(strings.TrimSuffix(file.Name, "/"), "/")
		appsIndex := -1
		for i, part := range parts {
			if strings.EqualFold(part, "Apps") {
				appsIndex = i
				break
			}
		}
		if appsIndex < 0 || appsIndex+3 != len(parts) {
			continue
		}
		folder, filename := parts[appsIndex+1], strings.ToLower(parts[appsIndex+2])
		if folder == "" || filename == ".env" {
			if filename == ".env" && folder != "" {
				envFiles[strings.Join(parts[:appsIndex+2], "/")] = file
			}
			continue
		}
		priority := map[string]int{
			"docker-compose.yml": 0, "docker-compose.yaml": 1,
			"compose.yml": 2, "compose.yaml": 3,
			"docker.yml": 4,
		}[filename]
		if _, ok := map[string]bool{
			"docker-compose.yml": true, "docker-compose.yaml": true,
			"compose.yml": true, "compose.yaml": true, "docker.yml": true,
		}[filename]; !ok {
			continue
		}
		if file.UncompressedSize64 > maxAppSourceComposeBytes {
			return nil, 0, errors.New("An app Compose file exceeds the 2 MiB limit.")
		}
		key := strings.Join(parts[:appsIndex+2], "/")
		old, exists := composeFiles[key]
		if !exists || priority < old.priority {
			composeFiles[key] = candidate{file: file, folder: folder, priority: priority}
		}
	}
	if len(composeFiles) == 0 {
		return nil, 0, errors.New("App list ZIP contains no Apps/<app>/docker-compose.yml or docker.yml files.")
	}
	keys := make([]string, 0, len(composeFiles))
	for key := range composeFiles {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	imported := make([]importedAppManifest, 0, len(keys))
	seenIDs := map[string]bool{}
	skipped := 0
	for _, key := range keys {
		item := composeFiles[key]
		slug := strings.Trim(appSourceSlugRe.ReplaceAllString(strings.ToLower(item.folder), "-"), "-")
		if slug == "" {
			slug = "app"
		}
		if len(slug) > 111 {
			slug = strings.Trim(slug[:111], "-")
		}
		id := sourceID + "-" + slug
		if !idRe.MatchString(id) || seenIDs[id] {
			return nil, 0, fmt.Errorf("App list contains duplicate or invalid app folder %q.", item.folder)
		}
		seenIDs[id] = true
		compose, err := readZipEntry(item.file, maxAppSourceComposeBytes)
		if err != nil {
			return nil, 0, err
		}
		compose, err = normalizeAppSourceCompose(compose, id)
		if err != nil {
			skipped++
			continue
		}
		app, err := parseAppCompose(compose, id)
		if err != nil {
			skipped++
			continue
		}
		manifest := importedAppManifest{ID: id, Compose: compose}
		if file := envFiles[key]; file != nil {
			manifest.EnvFile, err = readZipEntry(file, maxAppSourceComposeBytes)
			if err != nil {
				return nil, 0, err
			}
		}
		if app.Stack {
			imported = append(imported, manifest)
			continue
		}
		if err := validateAppSettings(app); err != nil {
			skipped++
			continue
		}
		imported = append(imported, manifest)
	}
	if len(imported) == 0 {
		return nil, skipped, errors.New("App list ZIP did not contain any compatible app definitions.")
	}
	return imported, skipped, nil
}

func readZipEntry(file *zip.File, limit int64) ([]byte, error) {
	reader, err := file.Open()
	if err != nil {
		return nil, errors.New("Could not read an app file from the ZIP.")
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, errors.New("Could not read an app file from the ZIP.")
	}
	if int64(len(data)) > limit {
		return nil, errors.New("An app file exceeds the allowed size limit.")
	}
	return data, nil
}

func normalizeAppSourceCompose(data []byte, id string) ([]byte, error) {
	var document map[string]any
	if err := yaml.Unmarshal(data, &document); err != nil || document == nil {
		return nil, errors.New("Could not decode the Compose file.")
	}
	nook, ok := document["x-nook"].(map[string]any)
	if !ok {
		nook = map[string]any{}
	}
	casaOS, _ := document["x-casaos"].(map[string]any)
	if stringValue(nook["name"]) == "" {
		nook["name"] = localizedAppSourceValue(casaOS["title"])
	}
	if stringValue(nook["description"]) == "" {
		nook["description"] = localizedAppSourceValue(casaOS["description"])
	}
	if stringValue(nook["icon_url"]) == "" {
		nook["icon_url"] = stringValue(casaOS["icon"])
	}
	nook["id"] = id
	document["x-nook"] = nook
	applyAppSourceEnvDefaults(document)
	normalized, err := yaml.Marshal(document)
	if err != nil {
		return nil, fmt.Errorf("Could not normalize app Compose file: %w", err)
	}
	return normalized, nil
}

func applyAppSourceEnvDefaults(document map[string]any) {
	defaults := map[string]string{
		"PUID": "1000",
		"PGID": "1000",
		"TZ":   "UTC",
	}
	services, ok := document["services"].(map[string]any)
	if !ok {
		return
	}
	for _, rawService := range services {
		service, ok := rawService.(map[string]any)
		if !ok {
			continue
		}
		environment, ok := service["environment"].(map[string]any)
		if !ok {
			continue
		}
		for key, rawValue := range environment {
			defaultValue, hasDefault := defaults[key]
			value, isString := rawValue.(string)
			if !hasDefault || !isString {
				continue
			}
			if value == "$"+key || value == "${"+key+"}" {
				environment[key] = defaultValue
				continue
			}
			for _, prefix := range []string{"${" + key + ":-", "${" + key + "-"} {
				if strings.HasPrefix(value, prefix) && strings.HasSuffix(value, "}") {
					if explicitDefault := strings.TrimSuffix(strings.TrimPrefix(value, prefix), "}"); explicitDefault != "" {
						environment[key] = explicitDefault
					}
					break
				}
			}
		}
	}
}

func localizedAppSourceValue(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	values, ok := value.(map[string]any)
	if !ok {
		return ""
	}
	for _, key := range []string{"en_US", "en_GB", "en"} {
		if text, ok := values[key].(string); ok && text != "" {
			return text
		}
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if text, ok := values[key].(string); ok && text != "" {
			return text
		}
	}
	return ""
}

func stringValue(value any) string {
	text, _ := value.(string)
	return text
}

func (a *Apps) appSourcesHandler(w http.ResponseWriter, r *http.Request) {
	a.sourcesMu.RLock()
	sources, err := a.readAppSources()
	a.sourcesMu.RUnlock()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	response := make([]appSourceResponse, 0, len(sources))
	for _, source := range sources {
		if source.Active {
			response = append(response, appSourceResponse{
				ID: source.ID, URL: source.URL, Name: source.Name, AppCount: len(source.AppIDs),
			})
		}
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *Apps) addAppSourceHandler(w http.ResponseWriter, r *http.Request) {
	var request appSourceRequest
	if !decodeJSON(w, r, &request, maxAppSourceURLBytes+1024) {
		return
	}
	sourceURL, err := validateAppSourceURL(request.URL)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	rawURL := sourceURL.String()
	id := appSourceID(rawURL)
	a.sourcesMu.Lock()
	sources, err := a.readAppSources()
	if err != nil {
		a.sourcesMu.Unlock()
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range sources {
		if sources[i].ID == id && sources[i].URL == rawURL {
			if sources[i].Active {
				a.sourcesMu.Unlock()
				writeErr(w, http.StatusConflict, "That app list is already added.")
				return
			}
			sources[i].Active = true
			if err := a.writeAppSources(sources); err != nil {
				a.sourcesMu.Unlock()
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			response := appSourceResponse{
				ID: sources[i].ID, URL: sources[i].URL, Name: sources[i].Name, AppCount: len(sources[i].AppIDs),
			}
			a.sourcesMu.Unlock()
			writeJSON(w, http.StatusCreated, response)
			return
		}
	}
	a.sourcesMu.Unlock()

	var archive []byte
	if a.fetchSource != nil {
		archive, err = a.fetchSource(r.Context(), sourceURL)
	} else {
		archive, err = fetchAppSourceArchive(r.Context(), sourceURL)
	}
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	manifests, skipped, err := parseAppSourceArchive(archive, id)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	source := appSource{
		ID: id, URL: rawURL, Name: appSourceName(sourceURL), Active: true,
		AppIDs: make([]string, 0, len(manifests)),
	}
	root := a.appSourceDir(id)
	if err := os.MkdirAll(filepath.Dir(root), 0o700); err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not create app list storage.")
		return
	}
	if _, err := ensureRealDirectory(filepath.Dir(root), 0o700); err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not access app list storage.")
		return
	}
	stage, err := os.MkdirTemp(filepath.Dir(root), "."+id+"-")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not prepare app list storage.")
		return
	}
	defer os.RemoveAll(stage)
	for _, manifest := range manifests {
		appDir := filepath.Join(stage, manifest.ID)
		if err := os.Mkdir(appDir, 0o700); err != nil {
			writeErr(w, http.StatusInternalServerError, "Could not store imported app definitions.")
			return
		}
		if err := writeAtomic(filepath.Join(appDir, "docker.yml"), manifest.Compose, 0o600); err != nil {
			writeErr(w, http.StatusInternalServerError, "Could not store imported app definitions.")
			return
		}
		if len(manifest.EnvFile) > 0 {
			if err := writeAtomic(filepath.Join(appDir, ".env"), manifest.EnvFile, 0o600); err != nil {
				writeErr(w, http.StatusInternalServerError, "Could not store imported app environment.")
				return
			}
		}
		source.AppIDs = append(source.AppIDs, manifest.ID)
	}
	a.sourcesMu.Lock()
	sources, err = a.readAppSources()
	if err != nil {
		a.sourcesMu.Unlock()
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for _, existing := range sources {
		if existing.ID == id {
			a.sourcesMu.Unlock()
			writeErr(w, http.StatusConflict, "That app list changed while it was being imported. Try again.")
			return
		}
	}
	if err := os.Rename(stage, root); err != nil {
		a.sourcesMu.Unlock()
		writeErr(w, http.StatusInternalServerError, "Could not finalize imported app definitions.")
		return
	}
	sources = append(sources, source)
	if err := a.writeAppSources(sources); err != nil {
		_ = os.RemoveAll(root)
		a.sourcesMu.Unlock()
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.sourcesMu.Unlock()
	writeJSON(w, http.StatusCreated, map[string]any{
		"id": source.ID, "url": source.URL, "name": source.Name,
		"app_count": len(source.AppIDs), "skipped_count": skipped,
	})
}

func (a *Apps) removeAppSourceHandler(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !appSourceIDRe.MatchString(id) {
		writeErr(w, http.StatusBadRequest, "Invalid app list.")
		return
	}
	a.sourcesMu.Lock()
	defer a.sourcesMu.Unlock()
	sources, err := a.readAppSources()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	found := false
	for i := range sources {
		if sources[i].ID == id && sources[i].Active {
			sources[i].Active = false
			found = true
			break
		}
	}
	if !found {
		writeErr(w, http.StatusNotFound, "That app list is not available.")
		return
	}
	if err := a.writeAppSources(sources); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *Apps) sourceCatalogApps() ([]App, error) {
	a.sourcesMu.RLock()
	sources, err := a.readAppSources()
	a.sourcesMu.RUnlock()
	if err != nil {
		return nil, err
	}
	var apps []App
	for _, source := range sources {
		for _, id := range source.AppIDs {
			if !idRe.MatchString(id) || !strings.HasPrefix(id, source.ID+"-") {
				return nil, errors.New("An app list contains an invalid app ID.")
			}
			name := filepath.Join(a.appSourceDir(source.ID), id, "docker.yml")
			data, err := os.ReadFile(name)
			if err != nil {
				return nil, fmt.Errorf("Could not read app %s: %w", id, err)
			}
			app, err := parseAppCompose(data, id)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			app.SourceID = source.ID
			app.SourceName = source.Name
			app.Available = source.Active
			if app.Stack {
				app.composeDir = filepath.Dir(name)
			}
			apps = append(apps, app)
		}
	}
	return apps, nil
}
