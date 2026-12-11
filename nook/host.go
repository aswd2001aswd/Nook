package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const nookMountRoot = "/mnt/nook"

var (
	diskUUIDRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	mountSlugRe = regexp.MustCompile(`[^a-z0-9-]+`)
	shareNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,79}$`)
	sambaUserRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$`)
)

type HostManager struct {
	mu         sync.Mutex
	dataDir    string
	filesRoot  string
	mountRoot  string
	systemdDir string
	sambaConf  string
	run        func(context.Context, string, string, ...string) (string, error)
}

func newHostManager(cfg Config, filesRoot string) *HostManager {
	return &HostManager{
		dataDir:    cfg.DataDir,
		filesRoot:  filesRoot,
		mountRoot:  nookMountRoot,
		systemdDir: "/etc/systemd/system",
		sambaConf:  "/etc/samba/smb.conf",
		run:        runProgram,
	}
}

type blockDevice struct {
	Path        string        `json:"path"`
	Type        string        `json:"type"`
	Size        string        `json:"size"`
	FSType      string        `json:"fstype"`
	Label       string        `json:"label"`
	UUID        string        `json:"uuid"`
	Mountpoints []*string     `json:"mountpoints"`
	Children    []blockDevice `json:"children"`
}

type MountDisk struct {
	Device   string `json:"device"`
	UUID     string `json:"uuid"`
	FS       string `json:"fs"`
	Label    string `json:"label"`
	Size     string `json:"size"`
	Mount    string `json:"mount,omitempty"`
	Managed  bool   `json:"managed"`
	CanMount bool   `json:"can_mount"`
}

type mountRecord struct {
	UUID  string `json:"uuid"`
	Label string `json:"label"`
	Mount string `json:"mount"`
	Unit  string `json:"unit"`
}

type sambaShare struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	User     string `json:"user"`
	ReadOnly bool   `json:"read_only"`
}

type shareRequest struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	ReadOnly *bool  `json:"read_only"`
}

func (h *HostManager) mountsPath() string {
	return filepath.Join(h.dataDir, "storage-mounts.json")
}

func (h *HostManager) sharesPath() string {
	return filepath.Join(h.dataDir, "samba-shares.json")
}

func readMountRecords(filename string) (map[string]mountRecord, error) {
	b, err := os.ReadFile(filename)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]mountRecord{}, nil
	}
	if err != nil {
		return nil, err
	}
	var records map[string]mountRecord
	if err := json.Unmarshal(b, &records); err != nil {
		return nil, fmt.Errorf("invalid Nook mount state: %w", err)
	}
	if records == nil {
		records = map[string]mountRecord{}
	}
	return records, nil
}

func readShares(filename string) ([]sambaShare, error) {
	b, err := os.ReadFile(filename)
	if errors.Is(err, os.ErrNotExist) {
		return []sambaShare{}, nil
	}
	if err != nil {
		return nil, err
	}
	var shares []sambaShare
	if err := json.Unmarshal(b, &shares); err != nil {
		return nil, fmt.Errorf("invalid Nook Samba share state: %w", err)
	}
	if shares == nil {
		shares = []sambaShare{}
	}
	return shares, nil
}

func writeAtomic(filename string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(filename), ".nook-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, filename)
}

func (h *HostManager) diskList() ([]MountDisk, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	output, err := h.run(ctx, "", "lsblk", "--json", "--paths", "--output", "PATH,TYPE,SIZE,FSTYPE,LABEL,UUID,MOUNTPOINTS")
	if err != nil {
		return nil, fmt.Errorf("Could not list disks: %w", err)
	}
	var reply struct {
		Devices []blockDevice `json:"blockdevices"`
	}
	if err := json.Unmarshal([]byte(output), &reply); err != nil {
		return nil, fmt.Errorf("Could not parse lsblk output: %w", err)
	}
	records, err := readMountRecords(h.mountsPath())
	if err != nil {
		return nil, err
	}
	out := []MountDisk{}
	var visit func(blockDevice)
	visit = func(d blockDevice) {
		if d.Type == "part" && d.UUID != "" && d.FSType != "" {
			disk := MountDisk{
				Device: d.Path, UUID: d.UUID, FS: d.FSType, Label: d.Label,
				Size: d.Size, CanMount: true,
			}
			for _, point := range d.Mountpoints {
				if point != nil && *point != "" {
					disk.Mount = *point
					disk.CanMount = false
					break
				}
			}
			if record, ok := records[d.UUID]; ok {
				disk.Managed = true
				disk.Mount = record.Mount
				disk.CanMount = false
			}
			out = append(out, disk)
		}
		for _, child := range d.Children {
			visit(child)
		}
	}
	for _, d := range reply.Devices {
		visit(d)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Label != out[j].Label {
			return out[i].Label < out[j].Label
		}
		return out[i].Device < out[j].Device
	})
	return out, nil
}

func (h *HostManager) disksHandler(w http.ResponseWriter, r *http.Request) {
	disks, err := h.diskList()
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, disks)
}

func (h *HostManager) mountHandler(w http.ResponseWriter, r *http.Request) {
	var request struct {
		UUID string `json:"uuid"`
	}
	if !decodeJSON(w, r, &request, 4096) {
		return
	}
	if !diskUUIDRe.MatchString(request.UUID) {
		writeErr(w, http.StatusBadRequest, "Choose a valid filesystem UUID.")
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.mountDisk(request.UUID); err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *HostManager) mountDisk(uuid string) error {
	disks, err := h.diskList()
	if err != nil {
		return err
	}
	var selected *MountDisk
	for i := range disks {
		if disks[i].UUID == uuid {
			if selected != nil {
				return errors.New("That filesystem UUID appears more than once. Resolve the duplicate UUIDs before mounting.")
			}
			selected = &disks[i]
		}
	}
	if selected == nil || !selected.CanMount {
		return errors.New("That filesystem is unavailable or already mounted.")
	}
	records, err := readMountRecords(h.mountsPath())
	if err != nil {
		return err
	}
	if _, exists := records[uuid]; exists {
		return errors.New("Nook already manages this filesystem.")
	}

	if err := os.MkdirAll(h.mountRoot, 0o755); err != nil {
		return fmt.Errorf("Could not create %s: %w", h.mountRoot, err)
	}
	root, err := filepath.EvalSymlinks(h.mountRoot)
	if err != nil || root != filepath.Clean(h.mountRoot) {
		return errors.New("The Nook mount directory must not be a symlink.")
	}
	slug := mountSlug(selected.Label, uuid)
	mountPoint := filepath.Join(h.mountRoot, slug)
	createdMountPoint := false
	if err := os.Mkdir(mountPoint, 0o755); err == nil {
		createdMountPoint = true
	} else if !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("Could not create the mount directory: %w", err)
	}
	info, err := os.Lstat(mountPoint)
	if err != nil {
		return fmt.Errorf("Could not inspect the mount directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("The mount directory must be a real directory.")
	}
	entries, err := os.ReadDir(mountPoint)
	if err != nil {
		if createdMountPoint {
			_ = os.Remove(mountPoint)
		}
		return fmt.Errorf("Could not inspect the mount directory: %w", err)
	}
	if len(entries) != 0 {
		if createdMountPoint {
			_ = os.Remove(mountPoint)
		}
		return errors.New("The mount directory is not empty.")
	}

	unit := "mnt-nook-" + slug + ".mount"
	unitPath := filepath.Join(h.systemdDir, unit)
	if _, err := os.Lstat(unitPath); err == nil {
		if createdMountPoint {
			_ = os.Remove(mountPoint)
		}
		return errors.New("A systemd mount unit already exists for this location.")
	} else if !errors.Is(err, os.ErrNotExist) {
		if createdMountPoint {
			_ = os.Remove(mountPoint)
		}
		return fmt.Errorf("Could not inspect the systemd mount unit: %w", err)
	}
	unitData := fmt.Sprintf("[Unit]\nDescription=Nook disk mount %s\n\n[Mount]\nWhat=/dev/disk/by-uuid/%s\nWhere=%s\nType=auto\nOptions=defaults,nofail\n\n[Install]\nWantedBy=local-fs.target\n", slug, uuid, mountPoint)
	if err := writeAtomic(unitPath, []byte(unitData), 0o644); err != nil {
		if createdMountPoint {
			_ = os.Remove(mountPoint)
		}
		return fmt.Errorf("Could not create the persistent mount unit: %w", err)
	}
	activationAttempted := false
	rollback := func() error {
		var failures []error
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if activationAttempted {
			if _, err := h.run(ctx, "", "systemctl", "disable", "--now", unit); err != nil {
				failures = append(failures, err)
			}
		}
		if err := os.Remove(unitPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, err)
		}
		if _, err := h.run(ctx, "", "systemctl", "daemon-reload"); err != nil {
			failures = append(failures, err)
		}
		if createdMountPoint {
			if err := os.Remove(mountPoint); err != nil && !errors.Is(err, os.ErrNotExist) {
				failures = append(failures, err)
			}
		}
		return errors.Join(failures...)
	}
	rollbackFailure := func(cause error) error {
		if rollbackErr := rollback(); rollbackErr != nil {
			return fmt.Errorf("%w (rollback also failed: %v)", cause, rollbackErr)
		}
		return cause
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := h.run(ctx, "", "systemctl", "daemon-reload"); err != nil {
		return rollbackFailure(fmt.Errorf("Could not reload systemd: %w", err))
	}
	activationAttempted = true
	if _, err := h.run(ctx, "", "systemctl", "enable", "--now", unit); err != nil {
		return rollbackFailure(fmt.Errorf("Could not mount the filesystem: %w", err))
	}
	records[uuid] = mountRecord{UUID: uuid, Label: selected.Label, Mount: mountPoint, Unit: unit}
	data, err := json.MarshalIndent(records, "", "  ")
	if err == nil {
		err = writeAtomic(h.mountsPath(), data, 0o600)
	}
	if err != nil {
		return rollbackFailure(fmt.Errorf("The filesystem mounted but Nook could not save its state: %w", err))
	}
	return nil
}

func mountSlug(label, uuid string) string {
	base := strings.ToLower(strings.TrimSpace(label))
	base = mountSlugRe.ReplaceAllString(base, "-")
	base = strings.Trim(base, "-")
	if len(base) > 24 {
		base = strings.Trim(base[:24], "-")
	}
	if base == "" {
		base = "disk"
	}
	sum := sha256.Sum256([]byte(uuid))
	uuidPart := hex.EncodeToString(sum[:8])
	return base + "-" + uuidPart
}

func (h *HostManager) unmountHandler(w http.ResponseWriter, r *http.Request) {
	uuid := r.PathValue("uuid")
	if !diskUUIDRe.MatchString(uuid) {
		writeErr(w, http.StatusBadRequest, "Invalid filesystem UUID.")
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.unmountDisk(uuid); err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *HostManager) unmountDisk(uuid string) error {
	records, err := readMountRecords(h.mountsPath())
	if err != nil {
		return err
	}
	record, ok := records[uuid]
	expectedMount := filepath.Join(h.mountRoot, mountSlug(record.Label, uuid))
	if !ok || record.Unit != "mnt-nook-"+mountSlug(record.Label, uuid)+".mount" || record.Mount != expectedMount {
		return errors.New("Nook does not manage that filesystem.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := h.run(ctx, "", "systemctl", "disable", "--now", record.Unit); err != nil {
		return fmt.Errorf("Could not unmount the filesystem. It may be in use: %w", err)
	}
	if err := os.Remove(filepath.Join(h.systemdDir, record.Unit)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("The filesystem was unmounted, but its systemd unit could not be removed: %w", err)
	}
	if _, err := h.run(ctx, "", "systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("The filesystem was unmounted, but systemd could not reload: %w", err)
	}
	delete(records, uuid)
	data, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return err
	}
	if err := writeAtomic(h.mountsPath(), data, 0o600); err != nil {
		return fmt.Errorf("The filesystem was unmounted, but Nook could not update its state: %w", err)
	}
	return nil
}

func (h *HostManager) sharesHandler(w http.ResponseWriter, r *http.Request) {
	shares, err := readShares(h.sharesPath())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, shares)
}

func (h *HostManager) syncSambaPassword(username, password string) error {
	if _, err := os.Stat(h.sambaConf); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return errors.New("Could not inspect the Samba configuration to sync the Nook password.")
	}
	if !sambaUserRe.MatchString(username) {
		return errors.New("The Nook username must use letters, numbers, dots, underscores, or dashes to be used with Samba.")
	}
	if _, err := user.Lookup(username); err != nil {
		return fmt.Errorf("Samba requires a local Linux account named %q to match the Nook username.", username)
	}
	if strings.ContainsAny(password, "\r\n\x00") {
		return errors.New("This Nook password contains characters that cannot be synchronized to Samba.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	input := password + "\n" + password + "\n"
	if _, err := h.run(ctx, input, "smbpasswd", "-s", "-a", username); err != nil {
		return fmt.Errorf("Could not sync the Nook password to Samba for account %q. Check that smbpasswd is installed and Nook runs as root.", username)
	}
	return nil
}

func (h *HostManager) addShareHandler(w http.ResponseWriter, r *http.Request, username string) {
	var request shareRequest
	if !decodeJSON(w, r, &request, 16<<10) {
		return
	}
	if !shareNameRe.MatchString(request.Name) || !sambaUserRe.MatchString(username) {
		writeErr(w, http.StatusBadRequest, "Share names and Nook usernames may contain only letters, numbers, dots, underscores, and dashes.")
		return
	}
	if _, err := user.Lookup(username); err != nil {
		writeErr(w, http.StatusBadRequest, "The Nook username must also exist as a local Linux account to create a Samba share.")
		return
	}
	path, err := h.sharePath(request.Path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	shares, err := readShares(h.sharesPath())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for _, share := range shares {
		if strings.EqualFold(share.Name, request.Name) {
			writeErr(w, http.StatusConflict, "A share with that name already exists.")
			return
		}
	}
	readOnly := true
	if request.ReadOnly != nil {
		readOnly = *request.ReadOnly
	}
	shares = append(shares, sambaShare{Name: request.Name, Path: path, User: username, ReadOnly: readOnly})
	if err := h.applyShares(shares); err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *HostManager) deleteShareHandler(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !shareNameRe.MatchString(name) {
		writeErr(w, http.StatusBadRequest, "Invalid share name.")
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	shares, err := readShares(h.sharesPath())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	next := make([]sambaShare, 0, len(shares))
	found := false
	for _, share := range shares {
		if strings.EqualFold(share.Name, name) {
			found = true
			continue
		}
		next = append(next, share)
	}
	if !found {
		writeErr(w, http.StatusNotFound, "That share does not exist.")
		return
	}
	if err := h.applyShares(next); err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *HostManager) sharePath(candidate string) (string, error) {
	if !filepath.IsAbs(candidate) {
		return "", errors.New("Share paths must be absolute.")
	}
	resolved, err := filepath.EvalSymlinks(filepath.Clean(candidate))
	if err != nil {
		return "", errors.New("The share folder must exist.")
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", errors.New("The share path must be a folder.")
	}
	allowed := false
	for _, root := range []string{h.filesRoot, h.mountRoot} {
		realRoot, err := filepath.EvalSymlinks(root)
		if err == nil && (resolved == realRoot || strings.HasPrefix(resolved, realRoot+string(filepath.Separator))) {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", errors.New("Share folders must be inside Nook's files folder or its managed disk mounts.")
	}
	if strings.ContainsAny(resolved, "\r\n\"\\") {
		return "", errors.New("Share paths cannot contain quotes or newlines.")
	}
	return resolved, nil
}

func (h *HostManager) applyShares(shares []sambaShare) error {
	mainConfig, err := os.ReadFile(h.sambaConf)
	if err != nil {
		return fmt.Errorf("Host Samba is not configured. Install Samba and ensure %s exists: %w", h.sambaConf, err)
	}
	oldDropIn, dropErr := os.ReadFile(filepath.Join(filepath.Dir(h.sambaConf), "nook-shares.conf"))
	if dropErr != nil && !errors.Is(dropErr, os.ErrNotExist) {
		return dropErr
	}
	oldState, stateErr := os.ReadFile(h.sharesPath())
	if stateErr != nil && !errors.Is(stateErr, os.ErrNotExist) {
		return stateErr
	}
	if errors.Is(stateErr, os.ErrNotExist) && dropErr == nil {
		return errors.New("The Nook Samba share configuration path already exists and is not managed by Nook.")
	}

	dropInPath := filepath.Join(filepath.Dir(h.sambaConf), "nook-shares.conf")
	includePath := "include = " + dropInPath
	nextMain := removeSambaInclude(mainConfig, includePath)
	var dropIn []byte
	if len(shares) > 0 {
		dropIn = []byte(renderSambaShares(shares))
		nextMain = addSambaInclude(nextMain, includePath)
	}
	rollback := func() error {
		var failures []error
		if dropErr == nil {
			if err := writeAtomic(dropInPath, oldDropIn, 0o644); err != nil {
				failures = append(failures, err)
			}
		} else if err := os.Remove(dropInPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, err)
		}
		if err := writeAtomic(h.sambaConf, mainConfig, 0o644); err != nil {
			failures = append(failures, err)
		}
		if stateErr == nil {
			if err := writeAtomic(h.sharesPath(), oldState, 0o600); err != nil {
				failures = append(failures, err)
			}
		} else if err := os.Remove(h.sharesPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := h.run(ctx, "", "systemctl", "reload", "smbd"); err != nil {
			failures = append(failures, err)
		}
		return errors.Join(failures...)
	}
	rollbackFailure := func(cause error) error {
		if rollbackErr := rollback(); rollbackErr != nil {
			return fmt.Errorf("%w (rollback also failed: %v)", cause, rollbackErr)
		}
		return cause
	}

	if len(shares) > 0 {
		if err := writeAtomic(dropInPath, dropIn, 0o644); err != nil {
			return fmt.Errorf("Could not write Nook's Samba share configuration: %w", err)
		}
	} else if err := os.Remove(dropInPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("Could not remove Nook's Samba share configuration: %w", err)
	}
	if err := writeAtomic(h.sambaConf, nextMain, 0o644); err != nil {
		return rollbackFailure(fmt.Errorf("Could not update the Samba configuration: %w", err))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := h.run(ctx, "", "testparm", "-s"); err != nil {
		return rollbackFailure(fmt.Errorf("Samba rejected the updated configuration: %w", err))
	}
	if _, err := h.run(ctx, "", "systemctl", "reload", "smbd"); err != nil {
		return rollbackFailure(fmt.Errorf("Could not reload the Samba service: %w", err))
	}
	state, err := json.MarshalIndent(shares, "", "  ")
	if err == nil {
		err = writeAtomic(h.sharesPath(), state, 0o600)
	}
	if err != nil {
		return rollbackFailure(fmt.Errorf("Samba was reloaded but Nook could not save its share list: %w", err))
	}
	return nil
}

func addSambaInclude(config []byte, include string) []byte {
	for _, line := range strings.Split(string(config), "\n") {
		if strings.TrimSpace(line) == include {
			return config
		}
	}
	lines := strings.Split(string(config), "\n")
	for i, line := range lines {
		if strings.EqualFold(strings.TrimSpace(line), "[global]") {
			lines = append(lines[:i+1], append([]string{include}, lines[i+1:]...)...)
			return []byte(strings.Join(lines, "\n"))
		}
	}
	return []byte("[global]\n" + include + "\n" + string(config))
}

func removeSambaInclude(config []byte, include string) []byte {
	lines := strings.Split(string(config), "\n")
	out := lines[:0]
	for _, line := range lines {
		if strings.TrimSpace(line) != include {
			out = append(out, line)
		}
	}
	return []byte(strings.Join(out, "\n"))
}

func renderSambaShares(shares []sambaShare) string {
	sort.Slice(shares, func(i, j int) bool { return strings.ToLower(shares[i].Name) < strings.ToLower(shares[j].Name) })
	var b strings.Builder
	for _, share := range shares {
		fmt.Fprintf(&b, "[%s]\n   path = \"%s\"\n   browseable = yes\n   guest ok = no\n   valid users = %s\n   read only = %s\n", share.Name, share.Path, share.User, map[bool]string{true: "yes", false: "no"}[share.ReadOnly])
		if !share.ReadOnly {
			b.WriteString("   create mask = 0664\n   directory mask = 0775\n")
		}
		b.WriteByte('\n')
	}
	return b.String()
}
