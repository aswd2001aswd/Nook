package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
	"time"
)

const nookRepository = "https://github.com/aswd2001aswd/Nook.git"

type UpdateStatus struct {
	Status  string `json:"status"`
	Phase   string `json:"phase"`
	Output  string `json:"output,omitempty"`
	Commit  string `json:"commit,omitempty"`
	Error   string `json:"error,omitempty"`
	Updated bool   `json:"updated"`
}

type UpdateManager struct {
	mu      sync.Mutex
	running bool
	status  UpdateStatus
	run     func(context.Context, string, string, ...string) (string, error)
}

func newUpdateManager() *UpdateManager {
	return &UpdateManager{
		status: UpdateStatus{Status: "idle", Phase: "Ready", Commit: nookBuildRevision()},
		run:    runProgram,
	}
}

func nookBuildRevision() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, setting := range info.Settings {
		if setting.Key == "vcs.revision" {
			if len(setting.Value) > 12 {
				return setting.Value[:12]
			}
			return setting.Value
		}
	}
	return ""
}

func (u *UpdateManager) statusHandler(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	status := u.status
	u.mu.Unlock()
	writeJSON(w, http.StatusOK, status)
}

func (u *UpdateManager) updateHandler(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	if u.running {
		u.mu.Unlock()
		writeErr(w, http.StatusConflict, "Nook is already being updated.")
		return
	}
	u.running = true
	u.status = UpdateStatus{Status: "running", Phase: "Preparing update", Commit: nookBuildRevision()}
	u.mu.Unlock()

	go u.runUpdate()
	writeJSON(w, http.StatusAccepted, u.currentStatus())
}

func (u *UpdateManager) currentStatus() UpdateStatus {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.status
}

func (u *UpdateManager) setStatus(status UpdateStatus) {
	u.mu.Lock()
	u.status = status
	u.mu.Unlock()
}

func (u *UpdateManager) setPhase(phase, output string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.status.Status = "running"
	u.status.Phase = phase
	if output != "" {
		u.status.Output = output
	}
}

func (u *UpdateManager) runUpdate() {
	defer func() {
		u.mu.Lock()
		u.running = false
		u.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	tempDir, err := os.MkdirTemp("", "nook-update-*")
	if err != nil {
		u.finishError(fmt.Sprintf("Could not create a temporary update directory: %v", err))
		return
	}
	defer os.RemoveAll(tempDir)

	u.setPhase("Downloading the latest Nook source", "")
	output, err := u.run(ctx, "", "git", "clone", "--depth", "1", nookRepository, tempDir)
	if err != nil {
		u.finishError(fmt.Sprintf("Could not download the latest Nook source: %v", err))
		return
	}
	u.setPhase("Building the updated Nook binary", stringsTrim(output))

	commit, err := u.downloadedRevision(ctx, tempDir)
	if err != nil {
		u.finishError(fmt.Sprintf("Could not identify the downloaded Nook version: %v", err))
		return
	}

	binaryPath := filepath.Join(tempDir, "nook-update")
	sourceDir := filepath.Join(tempDir, "nook")
	output, err = u.buildDownloadedSource(ctx, sourceDir, binaryPath)
	if err != nil {
		u.finishError(fmt.Sprintf("Could not build the update: %v", err))
		return
	}
	u.setPhase("Installing the updated Nook binary", stringsTrim(output))

	executable, err := os.Executable()
	if err != nil {
		u.finishError(fmt.Sprintf("Could not locate the running Nook binary: %v", err))
		return
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		u.finishError(fmt.Sprintf("Could not resolve the running Nook binary: %v", err))
		return
	}

	if err := installBinary(executable, binaryPath); err != nil {
		u.finishError(fmt.Sprintf("Could not install the update: %v", err))
		return
	}

	u.setPhase("Restarting Nook", "")
	if _, err := os.Stat("/run/systemd/system"); err == nil {
		if _, err := u.run(ctx, "", "systemctl", "restart", "nook"); err != nil {
			u.finishError(fmt.Sprintf("Nook was updated, but could not restart the service: %v", err))
			return
		}
	}

	status := UpdateStatus{
		Status:  "completed",
		Phase:   "Update completed",
		Commit:  commit,
		Updated: true,
	}
	u.setStatus(status)
}

func (u *UpdateManager) downloadedRevision(ctx context.Context, sourceDir string) (string, error) {
	output, err := u.run(ctx, "", "git", "-C", sourceDir, "rev-parse", "--short=12", "HEAD")
	if err != nil {
		return "", err
	}
	return stringsTrim(output), nil
}

func (u *UpdateManager) buildDownloadedSource(ctx context.Context, sourceDir, binaryPath string) (string, error) {
	return u.run(ctx, "", "go", "-C", sourceDir, "build", "-trimpath", "-ldflags", "-s -w", "-o", binaryPath, ".")
}

func (u *UpdateManager) finishError(message string) {
	status := u.currentStatus()
	status.Status = "failed"
	status.Phase = "Update failed"
	status.Error = message
	u.setStatus(status)
}

func installBinary(destination, source string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()

	info, err := in.Stat()
	if err != nil {
		return err
	}
	dir := filepath.Dir(destination)
	temp, err := os.CreateTemp(dir, ".nook-update-*")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer os.Remove(tempName)

	if err := temp.Chmod(info.Mode().Perm() | 0o111); err != nil {
		temp.Close()
		return err
	}
	out, err := os.OpenFile(source, os.O_RDONLY, 0)
	if err != nil {
		temp.Close()
		return err
	}
	defer out.Close()
	if _, err := io.Copy(temp, out); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempName, destination); err != nil {
		return err
	}
	return nil
}

func stringsTrim(value string) string {
	if len(value) > 4000 {
		return value[:4000] + "..."
	}
	for len(value) > 0 && (value[len(value)-1] == '\n' || value[len(value)-1] == '\r' || value[len(value)-1] == ' ' || value[len(value)-1] == '\t') {
		value = value[:len(value)-1]
	}
	return value
}
