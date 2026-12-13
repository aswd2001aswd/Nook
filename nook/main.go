// Nook: a small personal-cloud dashboard.
package main

import (
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
)

//go:embed web
var webFS embed.FS

var starterFolders = []string{"Documents", "Data", "Media"}

type Config struct {
	Addr       string
	DataDir    string
	FilesRoot  string
	DockerSock string
	AppsDir    string
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any, max int64) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, max))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeErr(w, http.StatusBadRequest, "Invalid request.")
		return false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeErr(w, http.StatusBadRequest, "Invalid request.")
		return false
	}
	return true
}

func main() {
	var cfg Config
	flag.StringVar(&cfg.Addr, "addr", ":8080", "listen address")
	flag.StringVar(&cfg.DataDir, "data", "./data", "directory for settings and app data")
	flag.StringVar(&cfg.FilesRoot, "files", "./data/files", "root directory exposed by the file manager")
	flag.StringVar(&cfg.DockerSock, "docker", "/var/run/docker.sock", "Docker socket path")
	flag.StringVar(&cfg.AppsDir, "apps", "", "optional directory with extra apps (one subfolder per app, containing docker.yml)")
	flag.Parse()

	for _, d := range []string{cfg.DataDir, cfg.FilesRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			log.Fatal(err)
		}
	}
	if err := createStarterFolders(cfg.FilesRoot); err != nil {
		log.Fatal(err)
	}
	cfg.DataDir, _ = filepath.Abs(cfg.DataDir)

	auth, err := newAuth(filepath.Join(cfg.DataDir, "auth.json"))
	if err != nil {
		log.Fatal(err)
	}
	files, err := newFiles(cfg.FilesRoot)
	if err != nil {
		log.Fatal(err)
	}
	cfg.FilesRoot = files.root
	docker := newDocker(cfg.DockerSock)
	apps := newApps(cfg, docker)
	compose := newCompose(cfg.DataDir)
	host := newHostManager(cfg, files.root)
	files.mountMu = &host.mu
	auth.setSambaPasswordSync(host.syncSambaPassword)
	sampler := startSampler()
	updates := newUpdateManager()

	mux := http.NewServeMux()

	// auth (public)
	mux.HandleFunc("GET /api/auth/status", auth.status)
	mux.HandleFunc("POST /api/auth/setup", auth.setup)
	mux.HandleFunc("POST /api/auth/login", auth.login)
	mux.HandleFunc("POST /api/auth/logout", auth.logout)

	// everything below requires a session
	p := auth.require
	mux.HandleFunc("GET /api/stats", p(sampler.handle))
	mux.HandleFunc("GET /api/update/status", p(updates.statusHandler))
	mux.HandleFunc("POST /api/update", p(updates.updateHandler))

	mux.HandleFunc("GET /api/containers", p(docker.listHandler))
	mux.HandleFunc("POST /api/containers/{id}/{action}", p(docker.actionHandler))
	mux.HandleFunc("DELETE /api/containers/{id}", p(docker.removeHandler))
	mux.HandleFunc("GET /api/containers/{id}/logs", p(docker.logsHandler))

	mux.HandleFunc("GET /api/apps", p(apps.listHandler))
	mux.HandleFunc("GET /api/app-sources", p(apps.appSourcesHandler))
	mux.HandleFunc("POST /api/app-sources", p(apps.addAppSourceHandler))
	mux.HandleFunc("DELETE /api/app-sources/{id}", p(apps.removeAppSourceHandler))
	mux.HandleFunc("POST /api/apps/{id}/install", p(apps.installHandler))
	mux.HandleFunc("GET /api/apps/{id}/install-progress", p(apps.installStatusHandler))
	mux.HandleFunc("POST /api/apps/{id}/stack/{action}", p(apps.stackActionHandler))
	mux.HandleFunc("DELETE /api/apps/{id}/stack", p(apps.stackRemoveHandler))

	mux.HandleFunc("POST /api/compose/import", p(compose.importHandler))

	mux.HandleFunc("GET /api/disks", p(host.disksHandler))
	mux.HandleFunc("POST /api/disks/mount", p(host.mountHandler))
	mux.HandleFunc("POST /api/disks/format", p(host.formatHandler))
	mux.HandleFunc("POST /api/disks/{uuid}/unmount", p(host.unmountHandler))

	mux.HandleFunc("GET /api/network-mounts", p(host.networkMountsHandler))
	mux.HandleFunc("POST /api/network-mounts", p(host.networkMountHandler))
	mux.HandleFunc("DELETE /api/network-mounts/{id}", p(host.deleteNetworkMountHandler))

	mux.HandleFunc("GET /api/shares", p(host.sharesHandler))
	mux.HandleFunc("POST /api/shares", auth.requireWithUser(host.addShareHandler))
	mux.HandleFunc("DELETE /api/shares/{name}", p(host.deleteShareHandler))

	mux.HandleFunc("GET /api/files", p(files.listHandler))
	mux.HandleFunc("GET /api/files/download", p(files.downloadHandler))
	mux.HandleFunc("GET /api/files/preview", p(files.previewHandler))
	mux.HandleFunc("GET /api/files/text", p(files.textHandler))
	mux.HandleFunc("PUT /api/files/text", p(files.textHandler))
	mux.HandleFunc("POST /api/files/upload", p(files.uploadHandler))
	mux.HandleFunc("POST /api/files/mkdir", p(files.mkdirHandler))
	mux.HandleFunc("POST /api/files/create", p(files.createHandler))
	mux.HandleFunc("POST /api/files/rename", p(files.renameHandler))
	mux.HandleFunc("DELETE /api/files", p(files.deleteHandler))

	sub, _ := fs.Sub(webFS, "web")
	mux.Handle("/", http.FileServer(http.FS(sub)))

	log.Printf("Nook listening on %s (data: %s, files: %s)", cfg.Addr, cfg.DataDir, files.root)
	log.Fatal(http.ListenAndServe(cfg.Addr, securityHeaders(mux)))
}

func createStarterFolders(root string) error {
	for _, name := range starterFolders {
		dir := filepath.Join(root, name)
		info, err := os.Lstat(dir)
		if err == nil {
			if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("starter folder %s must be a real directory", dir)
			}
			continue
		}
		if !os.IsNotExist(err) {
			return fmt.Errorf("could not inspect starter folder %s: %w", dir, err)
		}
		if err := os.Mkdir(dir, 0o755); err != nil && !os.IsExist(err) {
			return fmt.Errorf("could not create starter folder %s: %w", dir, err)
		}
		info, err = os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("starter folder %s must be a real directory", dir)
		}
	}
	return nil
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:")
		h.ServeHTTP(w, r)
	})
}
