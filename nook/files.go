package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"
)

var errOutside = errors.New("That path is outside the shared folder.")

const maxEditableFileSize = 1 << 20

// Files is a file manager confined to one root directory.
type Files struct {
	root    string
	mountMu *sync.Mutex
}

func newFiles(root string) (*Files, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	return &Files{root: real}, nil
}

func (f *Files) within(p string) bool {
	return p == f.root || strings.HasPrefix(p, f.root+string(filepath.Separator))
}

// resolve maps a user-supplied relative path to an absolute one, refusing anything that
// escapes the root, including via symlinks. For paths that don't exist yet, the deepest
// existing ancestor is checked instead.
func (f *Files) resolve(rel string) (string, error) {
	full := filepath.Join(f.root, filepath.FromSlash(path.Clean("/"+rel)))
	p := full
	for {
		real, err := filepath.EvalSymlinks(p)
		if err == nil {
			if !f.within(real) {
				return "", errOutside
			}
			return full, nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(p)
		if parent == p {
			return "", errOutside
		}
		p = parent
	}
}

func validName(n string) bool {
	return n != "" && n != "." && n != ".." && !strings.ContainsAny(n, `/\`) && !strings.ContainsRune(n, 0)
}

type entry struct {
	Name     string `json:"name"`
	IsDir    bool   `json:"is_dir"`
	Size     int64  `json:"size"`
	Modified int64  `json:"modified"`
}

func (f *Files) listHandler(w http.ResponseWriter, r *http.Request) {
	dir, err := f.resolve(r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	items, err := os.ReadDir(dir)
	if err != nil {
		writeErr(w, 404, "Folder not found.")
		return
	}
	out := []entry{}
	for _, it := range items {
		info, err := it.Info()
		if err != nil {
			continue
		}
		out = append(out, entry{it.Name(), info.IsDir(), info.Size(), info.ModTime().Unix()})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	writeJSON(w, 200, out)
}

func (f *Files) downloadHandler(w http.ResponseWriter, r *http.Request) {
	p, err := f.resolve(r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	st, err := os.Stat(p)
	if err != nil || st.IsDir() {
		writeErr(w, 404, "File not found.")
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename*=UTF-8''`+urlEscape(filepath.Base(p)))
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeFile(w, r, p)
}

var inlinePreviewTypes = map[string]string{
	".avif": "image/avif",
	".bmp":  "image/bmp",
	".gif":  "image/gif",
	".jpeg": "image/jpeg",
	".jpg":  "image/jpeg",
	".png":  "image/png",
	".webp": "image/webp",
	".mp3":  "audio/mpeg",
	".m4a":  "audio/mp4",
	".oga":  "audio/ogg",
	".ogg":  "audio/ogg",
	".wav":  "audio/wav",
	".flac": "audio/flac",
	".mp4":  "video/mp4",
	".ogv":  "video/ogg",
	".webm": "video/webm",
	".pdf":  "application/pdf",
}

var editableFileTypes = map[string]bool{
	".conf": true, ".css": true, ".csv": true, ".env": true, ".go": true,
	".html": true, ".ini": true, ".js": true, ".json": true, ".log": true,
	".md": true, ".py": true, ".sh": true, ".toml": true, ".txt": true,
	".xml": true, ".yaml": true, ".yml": true,
}

func isEditableFile(p string) bool {
	return editableFileTypes[strings.ToLower(filepath.Ext(p))]
}

func (f *Files) previewHandler(w http.ResponseWriter, r *http.Request) {
	p, err := f.resolve(r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	st, err := os.Stat(p)
	if err != nil || !st.Mode().IsRegular() {
		writeErr(w, http.StatusNotFound, "File not found.")
		return
	}
	contentType := inlinePreviewTypes[strings.ToLower(filepath.Ext(p))]
	if contentType == "" && isEditableFile(p) {
		contentType = "text/plain; charset=utf-8"
	}
	if contentType == "" {
		writeErr(w, http.StatusUnsupportedMediaType, "Preview is not supported for this file type.")
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", "inline")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if contentType == "application/pdf" {
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	}
	http.ServeFile(w, r, p)
}

type textFileBody struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

func (f *Files) textHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		f.readTextHandler(w, r)
		return
	}
	if r.Method == http.MethodPut {
		f.saveTextHandler(w, r)
		return
	}
	w.Header().Set("Allow", "GET, PUT")
	writeErr(w, http.StatusMethodNotAllowed, "Method not allowed.")
}

func (f *Files) readTextHandler(w http.ResponseWriter, r *http.Request) {
	p, err := f.resolve(r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !isEditableFile(p) {
		writeErr(w, http.StatusUnsupportedMediaType, "Editing is only supported for common text file types.")
		return
	}
	file, err := os.Open(p)
	if err != nil {
		writeErr(w, http.StatusNotFound, "File not found.")
		return
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil || !st.Mode().IsRegular() {
		writeErr(w, http.StatusBadRequest, "Only regular text files can be opened.")
		return
	}
	if st.Size() > maxEditableFileSize {
		writeErr(w, http.StatusRequestEntityTooLarge, "Text files larger than 1 MiB cannot be edited.")
		return
	}
	data, err := io.ReadAll(io.LimitReader(file, maxEditableFileSize+1))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not read the file.")
		return
	}
	if len(data) > maxEditableFileSize {
		writeErr(w, http.StatusRequestEntityTooLarge, "Text files larger than 1 MiB cannot be edited.")
		return
	}
	if !utf8.Valid(data) || strings.ContainsRune(string(data), 0) {
		writeErr(w, http.StatusUnsupportedMediaType, "This file is not valid UTF-8 text.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"content": string(data)})
}

func (f *Files) saveTextHandler(w http.ResponseWriter, r *http.Request) {
	var body textFileBody
	if !decodeJSON(w, r, &body, maxEditableFileSize*6+64*1024) {
		return
	}
	if !isEditableFile(body.Path) {
		writeErr(w, http.StatusUnsupportedMediaType, "Editing is only supported for common text file types.")
		return
	}
	if len(body.Content) > maxEditableFileSize {
		writeErr(w, http.StatusRequestEntityTooLarge, "Text files are limited to 1 MiB.")
		return
	}
	if !utf8.ValidString(body.Content) || strings.ContainsRune(body.Content, 0) {
		writeErr(w, http.StatusUnsupportedMediaType, "Only valid UTF-8 text can be saved.")
		return
	}
	p, err := f.resolve(body.Path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	mode := os.FileMode(0o644)
	var owner *syscall.Stat_t
	if st, err := os.Lstat(p); err == nil {
		if !st.Mode().IsRegular() || st.Mode()&os.ModeSymlink != 0 {
			writeErr(w, http.StatusBadRequest, "Only regular files can be edited.")
			return
		}
		if st.Size() > maxEditableFileSize {
			writeErr(w, http.StatusRequestEntityTooLarge, "Text files larger than 1 MiB cannot be edited.")
			return
		}
		mode = st.Mode().Perm()
		owner, _ = st.Sys().(*syscall.Stat_t)
	} else if os.IsNotExist(err) {
		writeErr(w, http.StatusNotFound, "File not found.")
		return
	} else {
		writeErr(w, http.StatusInternalServerError, "Could not inspect the file.")
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".nook-edit-*")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not save the file.")
		return
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		writeErr(w, http.StatusInternalServerError, "Could not save the file.")
		return
	}
	if owner != nil && os.Geteuid() == 0 {
		if err := tmp.Chown(int(owner.Uid), int(owner.Gid)); err != nil {
			tmp.Close()
			writeErr(w, http.StatusInternalServerError, "Could not preserve the file owner.")
			return
		}
	}
	if _, err := io.WriteString(tmp, body.Content); err != nil {
		tmp.Close()
		writeErr(w, http.StatusInternalServerError, "Could not save the file.")
		return
	}
	if err := tmp.Close(); err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not save the file.")
		return
	}
	if err := os.Rename(tmpPath, p); err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not save the file.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func urlEscape(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		} else {
			b.WriteString("%" + strings.ToUpper(string("0123456789abcdef"[c>>4])+string("0123456789abcdef"[c&15])))
		}
	}
	return b.String()
}

// uploadHandler streams multipart files straight to disk, so large uploads don't fill memory.
func (f *Files) uploadHandler(w http.ResponseWriter, r *http.Request) {
	dir, err := f.resolve(r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		writeErr(w, 400, "Upload must be multipart form data.")
		return
	}
	count := 0
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			writeErr(w, 400, "Upload was interrupted.")
			return
		}
		name := filepath.Base(part.FileName())
		if part.FileName() == "" || !validName(name) {
			continue
		}
		dst, err := f.resolve(path.Join(r.URL.Query().Get("path"), name))
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		// Never follow a symlink that already sits at the destination.
		if li, err := os.Lstat(dst); err == nil && li.Mode()&os.ModeSymlink != 0 {
			writeErr(w, 400, errOutside.Error())
			return
		}
		out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
		if err != nil {
			writeErr(w, 500, "Could not save "+name+".")
			return
		}
		_, err = io.Copy(out, part)
		out.Close()
		if err != nil {
			os.Remove(dst)
			writeErr(w, 500, "Could not save "+name+".")
			return
		}
		count++
	}
	_ = dir
	writeJSON(w, 200, map[string]int{"uploaded": count})
}

type pathBody struct {
	Path string `json:"path"`
	Name string `json:"name"`
}

func readBody(w http.ResponseWriter, r *http.Request) (pathBody, bool) {
	var b pathBody
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&b) != nil {
		writeErr(w, 400, "Invalid request.")
		return b, false
	}
	return b, true
}

func (f *Files) mkdirHandler(w http.ResponseWriter, r *http.Request) {
	b, ok := readBody(w, r)
	if !ok {
		return
	}
	if !validName(b.Name) {
		writeErr(w, 400, "Folder names can't contain slashes.")
		return
	}
	p, err := f.resolve(path.Join(b.Path, b.Name))
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := os.Mkdir(p, 0o755); err != nil {
		writeErr(w, 409, "Could not create that folder. It may already exist.")
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (f *Files) createHandler(w http.ResponseWriter, r *http.Request) {
	b, ok := readBody(w, r)
	if !ok {
		return
	}
	if !validName(b.Name) {
		writeErr(w, http.StatusBadRequest, "File names can't contain slashes.")
		return
	}
	if !isEditableFile(b.Name) {
		writeErr(w, http.StatusBadRequest, "Choose a supported text file extension, such as .txt or .md.")
		return
	}
	dir, err := f.resolve(b.Path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		writeErr(w, http.StatusNotFound, "Folder not found.")
		return
	}
	dst, err := f.resolve(path.Join(b.Path, b.Name))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	file, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, os.ErrExist) {
		writeErr(w, http.StatusConflict, "A file or folder with that name already exists.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not create the file.")
		return
	}
	if err := file.Close(); err != nil {
		os.Remove(dst)
		writeErr(w, http.StatusInternalServerError, "Could not create the file.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (f *Files) renameHandler(w http.ResponseWriter, r *http.Request) {
	unlock := f.lockMounts()
	defer unlock()
	b, ok := readBody(w, r)
	if !ok {
		return
	}
	if !validName(b.Name) {
		writeErr(w, 400, "Names can't contain slashes.")
		return
	}
	src, err := f.resolve(b.Path)
	if err != nil || src == f.root {
		writeErr(w, 400, "Can't rename that.")
		return
	}
	mounted, err := hasMountPointAtOrBelow(src)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not safely check for mounted filesystems.")
		return
	}
	if mounted {
		writeErr(w, 400, "Can't rename a folder that contains a mounted filesystem.")
		return
	}
	dst, err := f.resolve(path.Join(path.Dir("/"+b.Path), b.Name))
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if _, err := os.Lstat(dst); err == nil {
		writeErr(w, 409, "Something with that name already exists.")
		return
	}
	if err := os.Rename(src, dst); err != nil {
		writeErr(w, 500, "Could not rename.")
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (f *Files) deleteHandler(w http.ResponseWriter, r *http.Request) {
	unlock := f.lockMounts()
	defer unlock()
	p, err := f.resolve(r.URL.Query().Get("path"))
	if err != nil || p == f.root {
		writeErr(w, 400, "Can't delete that.")
		return
	}
	mounted, err := hasMountPointAtOrBelow(p)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not safely check for mounted filesystems.")
		return
	}
	if mounted {
		writeErr(w, 400, "Can't delete a folder that contains a mounted filesystem.")
		return
	}
	if err := os.RemoveAll(p); err != nil {
		writeErr(w, 500, "Could not delete.")
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (f *Files) lockMounts() func() {
	if f.mountMu == nil {
		return func() {}
	}
	f.mountMu.Lock()
	return f.mountMu.Unlock
}

func hasMountPointAtOrBelow(target string) (bool, error) {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false, err
	}
	return mountPointAtOrBelow(target, data), nil
}

func mountPointAtOrBelow(target string, data []byte) bool {
	target = filepath.Clean(target)
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		mountpoint := filepath.Clean(unescape.Replace(fields[4]))
		if mountpoint == target || strings.HasPrefix(mountpoint, target+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
