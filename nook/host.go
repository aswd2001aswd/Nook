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
	diskUUIDRe            = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	mountSlugRe           = regexp.MustCompile(`[^a-z0-9-]+`)
	networkHostRe         = regexp.MustCompile(`^(?:[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)(?:\.(?:[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?))*$`)
	networkExportRe       = regexp.MustCompile(`^/[A-Za-z0-9._/-]*$`)
	networkNameRe         = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	networkShareRe        = regexp.MustCompile(`^[A-Za-z0-9._$-]{1,80}$`)
	networkUserRe         = regexp.MustCompile(`^[A-Za-z0-9._@-]{1,128}$`)
	networkDomainRe       = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	networkMountIDRe      = regexp.MustCompile(`^[a-z0-9-]+-[a-f0-9]{16}$`)
	systemdUnitRe         = regexp.MustCompile(`^[A-Za-z0-9_.\\x-]+\.mount$`)
	shareNameRe           = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,79}$`)
	sambaUserRe           = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$`)
	errNetworkMountExists = errors.New("A network mount with that name and source already exists.")
	errDiskNotFormatable  = errors.New("That partition is mounted, belongs to the system disk, or is no longer available for formatting.")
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
	Device    string `json:"device"`
	UUID      string `json:"uuid"`
	FS        string `json:"fs"`
	Label     string `json:"label"`
	Size      string `json:"size"`
	Mount     string `json:"mount,omitempty"`
	Managed   bool   `json:"managed"`
	CanMount  bool   `json:"can_mount"`
	CanFormat bool   `json:"can_format"`
	RootDisk  bool   `json:"root_disk"`
}

type mountRecord struct {
	UUID  string `json:"uuid"`
	Label string `json:"label"`
	Mount string `json:"mount"`
	Unit  string `json:"unit"`
}

type networkMountRecord struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Type           string `json:"type"`
	Server         string `json:"server"`
	RemotePath     string `json:"remote_path"`
	Source         string `json:"source"`
	Mount          string `json:"mount"`
	Unit           string `json:"unit"`
	ReadOnly       bool   `json:"read_only"`
	Username       string `json:"username,omitempty"`
	CredentialFile string `json:"credential_file,omitempty"`
}

type networkMountRequest struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	Server     string `json:"server"`
	RemotePath string `json:"remote_path"`
	Username   string `json:"username"`
	Password   string `json:"password"`
	Domain     string `json:"domain"`
	Guest      bool   `json:"guest"`
	ReadOnly   bool   `json:"read_only"`
}

type networkMountInfo struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	Source   string `json:"source"`
	Mount    string `json:"mount"`
	ReadOnly bool   `json:"read_only"`
	Username string `json:"username,omitempty"`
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

func (h *HostManager) networkMountsPath() string {
	return filepath.Join(h.dataDir, "network-mounts.json")
}

func (h *HostManager) networkCredentialsDir() string {
	return filepath.Join(h.dataDir, "network-credentials")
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

func readNetworkMountRecords(filename string) (map[string]networkMountRecord, error) {
	b, err := os.ReadFile(filename)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]networkMountRecord{}, nil
	}
	if err != nil {
		return nil, err
	}
	var records map[string]networkMountRecord
	if err := json.Unmarshal(b, &records); err != nil {
		return nil, fmt.Errorf("invalid Nook network mount state: %w", err)
	}
	if records == nil {
		records = map[string]networkMountRecord{}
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
	var visit func(blockDevice, bool)
	visit = func(d blockDevice, rootDisk bool) {
		rootDisk = rootDisk || hasRootMount(d)
		if d.Type == "part" && d.Path != "" {
			disk := MountDisk{
				Device: d.Path, UUID: d.UUID, FS: d.FSType, Label: d.Label,
				Size: d.Size, CanMount: d.UUID != "" && d.FSType != "",
				CanFormat: true, RootDisk: rootDisk,
			}
			for _, point := range d.Mountpoints {
				if point != nil && *point != "" {
					disk.Mount = *point
					disk.CanMount = false
					disk.CanFormat = false
					break
				}
			}
			if rootDisk {
				disk.CanFormat = false
			}
			if record, ok := records[d.UUID]; ok {
				disk.Managed = true
				disk.Mount = record.Mount
				disk.CanMount = false
				disk.CanFormat = false
			}
			out = append(out, disk)
		}
		for _, child := range d.Children {
			visit(child, rootDisk)
		}
	}
	for _, d := range reply.Devices {
		visit(d, false)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Label != out[j].Label {
			return out[i].Label < out[j].Label
		}
		return out[i].Device < out[j].Device
	})
	return out, nil
}

func hasRootMount(d blockDevice) bool {
	for _, mount := range d.Mountpoints {
		if mount != nil && filepath.Clean(*mount) == string(filepath.Separator) {
			return true
		}
	}
	for _, child := range d.Children {
		if hasRootMount(child) {
			return true
		}
	}
	return false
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

func (h *HostManager) formatHandler(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Device     string `json:"device"`
		Filesystem string `json:"filesystem"`
	}
	if !decodeJSON(w, r, &request, 4096) {
		return
	}
	if request.Filesystem != "ext4" {
		writeErr(w, http.StatusBadRequest, "Nook currently supports formatting partitions as ext4.")
		return
	}
	if !filepath.IsAbs(request.Device) || !strings.HasPrefix(request.Device, "/dev/") || filepath.Clean(request.Device) != request.Device {
		writeErr(w, http.StatusBadRequest, "Choose a valid partition.")
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.formatDisk(request.Device); err != nil {
		if errors.Is(err, errDiskNotFormatable) {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *HostManager) formatDisk(device string) error {
	disks, err := h.diskList()
	if err != nil {
		return err
	}
	var selected *MountDisk
	for i := range disks {
		if disks[i].Device == device {
			if selected != nil {
				return errDiskNotFormatable
			}
			selected = &disks[i]
		}
	}
	if selected == nil || !selected.CanFormat || selected.RootDisk || selected.Mount != "" || selected.Managed {
		return errDiskNotFormatable
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	if _, err := h.run(ctx, "y\n", "mkfs.ext4", selected.Device); err != nil {
		return fmt.Errorf("Formatting %s as ext4 failed: %w", selected.Device, err)
	}
	return nil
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

func (h *HostManager) networkMountsHandler(w http.ResponseWriter, r *http.Request) {
	records, err := readNetworkMountRecords(h.networkMountsPath())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	mounts := make([]networkMountInfo, 0, len(records))
	for _, record := range records {
		mounts = append(mounts, networkMountInfo{
			ID: record.ID, Name: record.Name, Type: record.Type, Source: record.Source,
			Mount: record.Mount, ReadOnly: record.ReadOnly, Username: record.Username,
		})
	}
	sort.Slice(mounts, func(i, j int) bool { return mounts[i].Name < mounts[j].Name })
	writeJSON(w, http.StatusOK, mounts)
}

func (h *HostManager) networkMountHandler(w http.ResponseWriter, r *http.Request) {
	var request networkMountRequest
	if !decodeJSON(w, r, &request, 16<<10) {
		return
	}
	spec, err := validateNetworkMountRequest(request)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.mountNetworkShare(spec); err != nil {
		var status int
		switch {
		case errors.Is(err, errNetworkMountExists):
			status = http.StatusConflict
		default:
			status = http.StatusBadGateway
		}
		writeErr(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *HostManager) deleteNetworkMountHandler(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !networkMountIDRe.MatchString(id) {
		writeErr(w, http.StatusBadRequest, "Invalid network mount ID.")
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.unmountNetworkShare(id); err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

type networkMountSpec struct {
	record  networkMountRecord
	fsType  string
	options string
	creds   []byte
}

func validateNetworkMountRequest(request networkMountRequest) (networkMountSpec, error) {
	if !networkNameRe.MatchString(request.Name) {
		return networkMountSpec{}, errors.New("Choose a name using letters, numbers, dots, underscores, or dashes.")
	}
	if len(request.Server) > 253 || !networkHostRe.MatchString(request.Server) {
		return networkMountSpec{}, errors.New("Enter a server hostname or IPv4 address without a scheme.")
	}
	spec := networkMountSpec{record: networkMountRecord{
		Name: request.Name, Type: request.Type, Server: request.Server,
		RemotePath: request.RemotePath, ReadOnly: request.ReadOnly,
	}}
	switch request.Type {
	case "nfs":
		if !networkExportRe.MatchString(request.RemotePath) || filepath.Clean(request.RemotePath) != request.RemotePath {
			return networkMountSpec{}, errors.New("Enter an absolute NFS export path using letters, numbers, dots, underscores, slashes, or dashes.")
		}
		spec.record.Source = request.Server + ":" + request.RemotePath
		spec.fsType = "nfs"
		spec.options = "_netdev,nofail"
	case "smb":
		if request.RemotePath == "." || request.RemotePath == ".." || !networkShareRe.MatchString(request.RemotePath) {
			return networkMountSpec{}, errors.New("Enter a valid SMB share name.")
		}
		spec.record.Source = "//" + request.Server + "/" + request.RemotePath
		spec.fsType = "cifs"
		spec.options = "_netdev,nofail,iocharset=utf8"
		if request.Guest {
			if request.Username != "" || request.Password != "" || request.Domain != "" {
				return networkMountSpec{}, errors.New("Clear the SMB credentials when using guest access.")
			}
			spec.options += ",guest"
		} else {
			if !networkUserRe.MatchString(request.Username) || strings.ContainsAny(request.Password, "\r\n\x00") || (request.Domain != "" && !networkDomainRe.MatchString(request.Domain)) {
				return networkMountSpec{}, errors.New("Enter a valid SMB username, password, and optional domain.")
			}
			spec.record.Username = request.Username
			contents := "username=" + request.Username + "\npassword=" + request.Password + "\n"
			if request.Domain != "" {
				contents += "domain=" + request.Domain + "\n"
			}
			spec.creds = []byte(contents)
		}
	default:
		return networkMountSpec{}, errors.New("Choose NFS or SMB.")
	}
	if request.ReadOnly {
		spec.options += ",ro"
	}
	spec.record.ID = mountSlug(request.Name, request.Type+":"+spec.record.Source)
	return spec, nil
}

func (h *HostManager) mountNetworkShare(spec networkMountSpec) error {
	records, err := readNetworkMountRecords(h.networkMountsPath())
	if err != nil {
		return err
	}
	record := spec.record
	if _, exists := records[record.ID]; exists {
		return errNetworkMountExists
	}
	record.Mount = filepath.Join(h.filesRoot, "Network", record.ID)
	record.Unit, err = h.systemdMountUnit(record.Mount)
	if err != nil {
		return fmt.Errorf("Could not prepare the systemd mount unit: %w", err)
	}
	if !systemdUnitRe.MatchString(record.Unit) {
		return errors.New("systemd returned an invalid mount unit name.")
	}

	networkDir := filepath.Dir(record.Mount)
	parentCreated, err := ensureRealDirectory(networkDir, 0o755)
	if err != nil {
		return fmt.Errorf("Could not prepare the Files network folder: %w", err)
	}
	mountCreated, err := ensureEmptyMountDirectory(record.Mount)
	if err != nil {
		if mountCreated {
			_ = os.Remove(record.Mount)
		}
		if parentCreated {
			_ = os.Remove(networkDir)
		}
		return err
	}
	cleanupDirs := func() {
		if mountCreated {
			_ = os.Remove(record.Mount)
		}
		if parentCreated {
			_ = os.Remove(networkDir)
		}
	}

	if len(spec.creds) > 0 {
		if strings.ContainsAny(h.networkCredentialsDir(), ",\r\n") {
			cleanupDirs()
			return errors.New("The Nook data directory cannot contain commas or newlines for SMB credentials.")
		}
		record.CredentialFile, err = h.writeNetworkCredentials(record.ID, spec.creds)
		if err != nil {
			cleanupDirs()
			return fmt.Errorf("Could not save SMB credentials securely: %w", err)
		}
		spec.options += ",credentials=" + record.CredentialFile
	}

	unitPath := filepath.Join(h.systemdDir, record.Unit)
	if _, err := os.Lstat(unitPath); err == nil {
		if record.CredentialFile != "" {
			_ = os.Remove(record.CredentialFile)
		}
		cleanupDirs()
		return errNetworkMountExists
	} else if !errors.Is(err, os.ErrNotExist) {
		if record.CredentialFile != "" {
			_ = os.Remove(record.CredentialFile)
		}
		cleanupDirs()
		return fmt.Errorf("Could not inspect the systemd mount unit: %w", err)
	}
	unitData := fmt.Sprintf("[Unit]\nDescription=Nook network mount %s\nWants=network-online.target\nAfter=network-online.target\n\n[Mount]\nWhat=%s\nWhere=%s\nType=%s\nOptions=%s\nTimeoutSec=30\n\n[Install]\nWantedBy=remote-fs.target\n",
		record.ID, systemdQuote(spec.record.Source), systemdQuote(record.Mount), spec.fsType, systemdQuote(spec.options))
	if err := writeAtomic(unitPath, []byte(unitData), 0o644); err != nil {
		if record.CredentialFile != "" {
			_ = os.Remove(record.CredentialFile)
		}
		cleanupDirs()
		return fmt.Errorf("Could not create the network mount unit: %w", err)
	}
	activationAttempted := false
	rollback := func() error {
		var failures []error
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if activationAttempted {
			if _, err := h.run(ctx, "", "systemctl", "disable", "--now", record.Unit); err != nil {
				failures = append(failures, err)
			}
		}
		if err := os.Remove(unitPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, err)
		}
		if _, err := h.run(ctx, "", "systemctl", "daemon-reload"); err != nil {
			failures = append(failures, err)
		}
		if record.CredentialFile != "" {
			if err := os.Remove(record.CredentialFile); err != nil && !errors.Is(err, os.ErrNotExist) {
				failures = append(failures, err)
			}
		}
		cleanupDirs()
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
	if _, err := h.run(ctx, "", "systemctl", "enable", "--now", record.Unit); err != nil {
		return rollbackFailure(fmt.Errorf("Could not mount the network share: %w", err))
	}
	records[record.ID] = record
	data, err := json.MarshalIndent(records, "", "  ")
	if err == nil {
		err = writeAtomic(h.networkMountsPath(), data, 0o600)
	}
	if err != nil {
		return rollbackFailure(fmt.Errorf("The share mounted but Nook could not save its state: %w", err))
	}
	return nil
}

func (h *HostManager) unmountNetworkShare(id string) error {
	records, err := readNetworkMountRecords(h.networkMountsPath())
	if err != nil {
		return err
	}
	record, ok := records[id]
	expectedMount := filepath.Join(h.filesRoot, "Network", id)
	expectedCredentials := filepath.Join(h.networkCredentialsDir(), id+".credentials")
	if !ok || record.ID != id || record.Mount != expectedMount ||
		(record.CredentialFile != "" && record.CredentialFile != expectedCredentials) {
		return errors.New("Nook does not manage that network mount.")
	}
	expectedUnit, err := h.systemdMountUnit(record.Mount)
	if err != nil || record.Unit != expectedUnit || !systemdUnitRe.MatchString(record.Unit) {
		return errors.New("The saved network mount unit is invalid.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := h.run(ctx, "", "systemctl", "disable", "--now", record.Unit); err != nil {
		return fmt.Errorf("Could not unmount the network share. It may be in use: %w", err)
	}
	unitPath := filepath.Join(h.systemdDir, record.Unit)
	if err := os.Remove(unitPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("The share was unmounted, but its systemd unit could not be removed: %w", err)
	}
	if _, err := h.run(ctx, "", "systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("The share was unmounted, but systemd could not reload: %w", err)
	}
	delete(records, id)
	data, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return err
	}
	if err := writeAtomic(h.networkMountsPath(), data, 0o600); err != nil {
		return fmt.Errorf("The share was unmounted, but Nook could not update its state: %w", err)
	}
	if record.CredentialFile != "" {
		if err := os.Remove(record.CredentialFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("The share was unmounted, but its saved credentials could not be removed: %w", err)
		}
	}
	if err := os.Remove(record.Mount); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("The share was unmounted, but its empty mount folder could not be removed: %w", err)
	}
	_ = os.Remove(filepath.Dir(record.Mount))
	return nil
}

func (h *HostManager) systemdMountUnit(mountPoint string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	output, err := h.run(ctx, "", "systemd-escape", "--path", "--suffix=mount", mountPoint)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(output), nil
}

func ensureRealDirectory(dir string, mode os.FileMode) (bool, error) {
	created := false
	if err := os.Mkdir(dir, mode); err == nil {
		created = true
	} else if !errors.Is(err, os.ErrExist) {
		return false, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return created, err
	}
	real, realErr := filepath.EvalSymlinks(dir)
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || realErr != nil || real != filepath.Clean(dir) {
		return created, errors.New("The mount folder must be a real directory, not a symlink.")
	}
	return created, nil
}

func ensureEmptyMountDirectory(dir string) (bool, error) {
	created, err := ensureRealDirectory(dir, 0o755)
	if err != nil {
		return created, fmt.Errorf("Could not create a safe mount folder: %w", err)
	}
	mounted, err := hasMountPointAtOrBelow(dir)
	if err != nil {
		return created, fmt.Errorf("Could not check whether the Files folder is already mounted: %w", err)
	}
	if mounted {
		return created, errors.New("That Files folder is already a mount point.")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return created, fmt.Errorf("Could not inspect the mount folder: %w", err)
	}
	if len(entries) != 0 {
		return created, errors.New("The mount folder must be empty.")
	}
	return created, nil
}

func (h *HostManager) writeNetworkCredentials(id string, contents []byte) (string, error) {
	dir := h.networkCredentialsDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("the credentials directory must be a real directory")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", err
	}
	filename := filepath.Join(dir, id+".credentials")
	file, err := os.OpenFile(filename, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := file.Write(contents); err != nil {
		file.Close()
		os.Remove(filename)
		return "", err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		os.Remove(filename)
		return "", err
	}
	if err := file.Close(); err != nil {
		os.Remove(filename)
		return "", err
	}
	return filename, nil
}

func systemdQuote(value string) string {
	value = strings.NewReplacer(
		"\\", "\\\\", `"`, `\"`, "\t", `\t`, "\n", `\n`, "\r", `\r`, "%", "%%",
	).Replace(value)
	return `"` + value + `"`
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
		candidate = filepath.Join(h.filesRoot, filepath.FromSlash(candidate))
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
