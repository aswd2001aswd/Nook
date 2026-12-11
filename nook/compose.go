package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const maxComposeSize = 1 << 20

var composeProjectRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

type Compose struct {
	mu      sync.Mutex
	dataDir string
	run     func(context.Context, string, string, ...string) (string, error)
}

func newCompose(dataDir string) *Compose {
	return &Compose{dataDir: dataDir, run: runProgram}
}

func (c *Compose) importHandler(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxComposeSize+(64<<10))
	if err := r.ParseMultipartForm(maxComposeSize); err != nil {
		writeErr(w, http.StatusBadRequest, "Upload or paste a Compose YAML document smaller than 1 MiB.")
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}

	project := strings.TrimSpace(r.FormValue("project"))
	if !composeProjectRe.MatchString(project) {
		writeErr(w, http.StatusBadRequest, "Project names must start with a lowercase letter or number and contain only lowercase letters, numbers, dashes, or underscores.")
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	source := r.FormValue("source")
	if source == "" {
		source = "upload"
	}
	var content []byte
	switch source {
	case "paste":
		content = []byte(r.FormValue("compose_text"))
	case "upload":
		file, _, err := r.FormFile("compose")
		if err != nil {
			writeErr(w, http.StatusBadRequest, "Choose a Compose YAML file.")
			return
		}
		defer file.Close()
		content, err = io.ReadAll(io.LimitReader(file, maxComposeSize+1))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "Could not read the uploaded Compose file.")
			return
		}
	default:
		writeErr(w, http.StatusBadRequest, "Choose either a file upload or pasted Compose YAML.")
		return
	}
	if len(content) == 0 || len(content) > maxComposeSize {
		writeErr(w, http.StatusBadRequest, "Compose files must be between 1 byte and 1 MiB.")
		return
	}

	dir := filepath.Join(c.dataDir, "compose", project)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not store the Compose file.")
		return
	}
	filename := filepath.Join(dir, "compose.yaml")
	if err := writeAtomic(filename, content, 0o600); err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not store the Compose file.")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Minute)
	defer cancel()
	args := []string{"compose", "--project-name", project, "--file", filename}
	if _, err := c.run(ctx, "", "docker", append(args, "config", "--quiet")...); err != nil {
		writeErr(w, http.StatusBadGateway, fmt.Sprintf("Compose validation failed: %v", err))
		return
	}
	if output, err := c.run(ctx, "", "docker", append(args, "up", "--detach")...); err != nil {
		writeErr(w, http.StatusBadGateway, fmt.Sprintf("Compose deployment failed: %v", err))
		return
	} else {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "project": project, "output": strings.TrimSpace(output)})
	}
}

func runProgram(ctx context.Context, stdin, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	output, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(output))
	if len(text) > 4000 {
		text = text[:4000] + "..."
	}
	if err != nil {
		if text == "" {
			return "", fmt.Errorf("%s failed: %w", filepath.Base(name), err)
		}
		return "", fmt.Errorf("%s", text)
	}
	return text, nil
}
