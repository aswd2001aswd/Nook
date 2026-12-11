package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

func TestMountSlugIsSafeAndUnique(t *testing.T) {
	first := mountSlug("../../USB disk", "aabb-ccdd-eeff")
	second := mountSlug("USB disk", "1122-3344-5566")
	if strings.ContainsAny(first, `/ .`) || first == second {
		t.Fatalf("unsafe or non-unique mount slugs: %q, %q", first, second)
	}
}

func TestSambaIncludeIsIdempotentAndRemovable(t *testing.T) {
	config := []byte("[global]\n   workgroup = WORKGROUP\n\n[homes]\n")
	include := "include = /etc/samba/nook-shares.conf"
	updated := addSambaInclude(config, include)
	if strings.Count(string(updated), include) != 1 {
		t.Fatalf("include count after add = %d", strings.Count(string(updated), include))
	}
	updated = addSambaInclude(updated, include)
	if strings.Count(string(updated), include) != 1 {
		t.Fatal("adding the include twice duplicated it")
	}
	if strings.Contains(string(removeSambaInclude(updated, include)), include) {
		t.Fatal("include was not removed")
	}
}

func TestRenderSambaShares(t *testing.T) {
	got := renderSambaShares([]sambaShare{{
		Name: "media", Path: "/mnt/nook/media", User: "alice", ReadOnly: true,
	}})
	for _, want := range []string{"[media]", `path = "/mnt/nook/media"`, "guest ok = no", "valid users = alice", "read only = yes"} {
		if !strings.Contains(got, want) {
			t.Errorf("rendered Samba config does not contain %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "create mask") {
		t.Fatal("read-only shares should not receive write masks")
	}
}

func TestSyncSambaPasswordUsesNookPasswordOnStdin(t *testing.T) {
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if !sambaUserRe.MatchString(current.Username) {
		t.Skipf("current system username %q is not a valid Samba username", current.Username)
	}
	conf := filepath.Join(t.TempDir(), "smb.conf")
	if err := os.WriteFile(conf, []byte("[global]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var gotInput, gotName string
	var gotArgs []string
	h := &HostManager{
		sambaConf: conf,
		run: func(_ context.Context, input, name string, args ...string) (string, error) {
			gotInput, gotName, gotArgs = input, name, args
			return "", nil
		},
	}
	if err := h.syncSambaPassword(current.Username, "nook-secret"); err != nil {
		t.Fatal(err)
	}
	if gotName != "smbpasswd" || strings.Join(gotArgs, " ") != "-s -a "+current.Username {
		t.Fatalf("smbpasswd invocation = %s %v", gotName, gotArgs)
	}
	if gotInput != "nook-secret\nnook-secret\n" {
		t.Fatalf("smbpasswd stdin = %q", gotInput)
	}
}

func TestSyncSambaPasswordSkipsWhenSambaIsNotConfigured(t *testing.T) {
	called := false
	h := &HostManager{
		sambaConf: filepath.Join(t.TempDir(), "missing-smb.conf"),
		run: func(context.Context, string, string, ...string) (string, error) {
			called = true
			return "", nil
		},
	}
	if err := h.syncSambaPassword("nook-user", "nook-secret"); err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("smbpasswd ran without a Samba configuration")
	}
}

func TestAddShareUsesAuthenticatedNookUsername(t *testing.T) {
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if !sambaUserRe.MatchString(current.Username) {
		t.Skipf("current system username %q is not a valid Samba username", current.Username)
	}
	root := t.TempDir()
	filesRoot := filepath.Join(root, "files")
	sharePath := filepath.Join(filesRoot, "media")
	if err := os.MkdirAll(sharePath, 0o755); err != nil {
		t.Fatal(err)
	}
	sambaDir := filepath.Join(root, "samba")
	if err := os.MkdirAll(sambaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sambaConf := filepath.Join(sambaDir, "smb.conf")
	if err := os.WriteFile(sambaConf, []byte("[global]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := &HostManager{
		dataDir: filepath.Join(root, "data"), filesRoot: filesRoot,
		mountRoot: filepath.Join(root, "mounts"), sambaConf: sambaConf,
		run: func(context.Context, string, string, ...string) (string, error) { return "", nil },
	}
	body, err := json.Marshal(shareRequest{Name: "media", Path: sharePath})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/shares", strings.NewReader(string(body)))
	res := httptest.NewRecorder()
	h.addShareHandler(res, req, current.Username)
	if res.Code != http.StatusOK {
		t.Fatalf("add share status = %d, body = %s", res.Code, res.Body.String())
	}
	stored, err := os.ReadFile(h.sharesPath())
	if err != nil {
		t.Fatal(err)
	}
	var shares []sambaShare
	if err := json.Unmarshal(stored, &shares); err != nil {
		t.Fatal(err)
	}
	if len(shares) != 1 || shares[0].User != current.Username {
		t.Fatalf("stored shares = %#v, want user %q", shares, current.Username)
	}
}

func TestSharePathStaysWithinAllowedRoots(t *testing.T) {
	root := t.TempDir()
	files := filepath.Join(root, "files")
	mounts := filepath.Join(root, "mounts")
	outside := filepath.Join(root, "outside")
	for _, dir := range []string{files, mounts, outside} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	inside := filepath.Join(files, "media")
	if err := os.Mkdir(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	h := &HostManager{filesRoot: files, mountRoot: mounts}
	got, err := h.sharePath(inside)
	if err != nil || got != inside {
		t.Fatalf("sharePath(%q) = %q, %v", inside, got, err)
	}
	if _, err := h.sharePath(outside); err == nil {
		t.Fatal("outside folder was accepted")
	}
	link := filepath.Join(files, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if _, err := h.sharePath(link); err == nil {
		t.Fatal("symlink escaping allowed roots was accepted")
	}
}

func TestPersistentMountLifecycleUsesSystemdWithoutFormatting(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	systemdDir := filepath.Join(root, "systemd")
	mountRoot := filepath.Join(root, "mnt", "nook")
	if err := os.MkdirAll(systemdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var commands []string
	h := &HostManager{
		dataDir: dataDir, mountRoot: mountRoot, systemdDir: systemdDir,
		run: func(_ context.Context, _, name string, args ...string) (string, error) {
			commands = append(commands, name+" "+strings.Join(args, " "))
			if name == "lsblk" {
				return `{"blockdevices":[{"path":"/dev/sdb1","type":"part","size":"64G","fstype":"ext4","label":"Backup Disk","uuid":"abcd-1234","mountpoints":null}]}`, nil
			}
			return "", nil
		},
	}
	if err := h.mountDisk("abcd-1234"); err != nil {
		t.Fatal(err)
	}
	slug := mountSlug("Backup Disk", "abcd-1234")
	mountPoint := filepath.Join(mountRoot, slug)
	unit := filepath.Join(systemdDir, "mnt-nook-"+slug+".mount")
	data, err := os.ReadFile(unit)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"What=/dev/disk/by-uuid/abcd-1234", "Where=" + mountPoint, "Options=defaults,nofail", "WantedBy=local-fs.target"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("mount unit does not contain %q:\n%s", want, data)
		}
	}
	for _, command := range commands {
		if strings.Contains(command, "mkfs") {
			t.Fatalf("unexpected formatting command: %s", command)
		}
	}
	if err := h.unmountDisk("abcd-1234"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(unit); !os.IsNotExist(err) {
		t.Fatalf("mount unit still exists: %v", err)
	}
}

func TestApplySharesWritesAndRemovesManagedConfig(t *testing.T) {
	root := t.TempDir()
	sambaDir := filepath.Join(root, "samba")
	if err := os.MkdirAll(sambaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(sambaDir, "smb.conf")
	if err := os.WriteFile(config, []byte("[global]\n   workgroup = WORKGROUP\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := &HostManager{
		dataDir: filepath.Join(root, "data"), sambaConf: config,
		run: func(_ context.Context, _, name string, args ...string) (string, error) {
			return "", nil
		},
	}
	shares := []sambaShare{{Name: "media", Path: "/mnt/nook/media", User: "alice", ReadOnly: true}}
	if err := h.applyShares(shares); err != nil {
		t.Fatal(err)
	}
	managed, err := os.ReadFile(filepath.Join(sambaDir, "nook-shares.conf"))
	if err != nil || !strings.Contains(string(managed), "[media]") {
		t.Fatalf("managed config = %q, err = %v", managed, err)
	}
	mainConfig, err := os.ReadFile(config)
	if err != nil || !strings.Contains(string(mainConfig), "include = "+filepath.Join(sambaDir, "nook-shares.conf")) {
		t.Fatalf("main config = %q, err = %v", mainConfig, err)
	}
	if err := h.applyShares([]sambaShare{}); err != nil {
		t.Fatal(err)
	}
	mainConfig, err = os.ReadFile(config)
	if err != nil || strings.Contains(string(mainConfig), "nook-shares.conf") {
		t.Fatalf("managed include remains after removing shares: %q, err = %v", mainConfig, err)
	}
	if _, err := os.Stat(filepath.Join(sambaDir, "nook-shares.conf")); !os.IsNotExist(err) {
		t.Fatalf("managed config still exists: %v", err)
	}
}

func TestApplySharesRollsBackWhenSambaRejectsConfig(t *testing.T) {
	root := t.TempDir()
	sambaDir := filepath.Join(root, "samba")
	if err := os.MkdirAll(sambaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(sambaDir, "smb.conf")
	original := []byte("[global]\n   workgroup = WORKGROUP\n")
	if err := os.WriteFile(config, original, 0o644); err != nil {
		t.Fatal(err)
	}
	h := &HostManager{
		dataDir: filepath.Join(root, "data"), sambaConf: config,
		run: func(_ context.Context, _, name string, args ...string) (string, error) {
			if name == "testparm" {
				return "", errors.New("invalid config")
			}
			return "", nil
		},
	}
	err := h.applyShares([]sambaShare{{Name: "media", Path: "/mnt/nook/media", User: "alice", ReadOnly: true}})
	if err == nil || !strings.Contains(err.Error(), "Samba rejected") {
		t.Fatalf("applyShares error = %v", err)
	}
	got, err := os.ReadFile(config)
	if err != nil || string(got) != string(original) {
		t.Fatalf("smb.conf after rollback = %q, err = %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(sambaDir, "nook-shares.conf")); !os.IsNotExist(err) {
		t.Fatalf("managed config remains after rollback: %v", err)
	}
}
