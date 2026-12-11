package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	cookieName  = "nook_session"
	sessionTTL  = 7 * 24 * time.Hour
	pbkdf2Iters = 200_000
	maxFails    = 5
	failWindow  = 10 * time.Minute
)

type userRecord struct {
	Username string `json:"username"`
	Salt     string `json:"salt"`
	Hash     string `json:"hash"`
	Secret   string `json:"secret"` // signs session cookies
}

type Auth struct {
	mu                sync.Mutex
	path              string
	rec               *userRecord
	fails             map[string][]time.Time
	sambaPasswordSync func(string, string) error
}

func newAuth(path string) (*Auth, error) {
	a := &Auth{path: path, fails: map[string][]time.Time{}}
	b, err := os.ReadFile(path)
	if err == nil {
		var r userRecord
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, err
		}
		a.rec = &r
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	return a, nil
}

func (a *Auth) setSambaPasswordSync(syncPassword func(string, string) error) {
	a.mu.Lock()
	a.sambaPasswordSync = syncPassword
	a.mu.Unlock()
}

func (a *Auth) syncSambaPassword(username, password string) string {
	a.mu.Lock()
	syncPassword := a.sambaPasswordSync
	a.mu.Unlock()
	if syncPassword == nil {
		return ""
	}
	if err := syncPassword(username, password); err != nil {
		return err.Error()
	}
	return ""
}

// pbkdf2SHA256 is a minimal PBKDF2 (RFC 8018) so we need no external modules.
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	prf := hmac.New(sha256.New, password)
	hLen := prf.Size()
	blocks := (keyLen + hLen - 1) / hLen
	dk := make([]byte, 0, blocks*hLen)
	u := make([]byte, hLen)
	for block := 1; block <= blocks; block++ {
		prf.Reset()
		prf.Write(salt)
		prf.Write([]byte{byte(block >> 24), byte(block >> 16), byte(block >> 8), byte(block)})
		dk = prf.Sum(dk)
		t := dk[len(dk)-hLen:]
		copy(u, t)
		for n := 2; n <= iter; n++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(u[:0])
			for x := range u {
				t[x] ^= u[x]
			}
		}
	}
	return dk[:keyLen]
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func (a *Auth) sign(payload string) string {
	m := hmac.New(sha256.New, []byte(a.rec.Secret))
	m.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (a *Auth) issue(w http.ResponseWriter, r *http.Request, user string) {
	exp := time.Now().Add(sessionTTL)
	payload := base64.RawURLEncoding.EncodeToString([]byte(user + "|" + strconv.FormatInt(exp.Unix(), 10)))
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: payload + "." + a.sign(payload), Path: "/",
		Expires: exp, HttpOnly: true, SameSite: http.SameSiteStrictMode,
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
	})
}

// currentUser returns the signed-in username, or "".
func (a *Auth) currentUser(r *http.Request) string {
	a.mu.Lock()
	rec := a.rec
	a.mu.Unlock()
	if rec == nil {
		return ""
	}
	c, err := r.Cookie(cookieName)
	if err != nil {
		return ""
	}
	parts := strings.Split(c.Value, ".")
	if len(parts) != 2 || subtle.ConstantTimeCompare([]byte(parts[1]), []byte(a.sign(parts[0]))) != 1 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return ""
	}
	f := strings.SplitN(string(raw), "|", 2)
	if len(f) != 2 {
		return ""
	}
	exp, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return ""
	}
	return f[0]
}

// require guards a handler: valid session, plus a custom header on state-changing
// requests (a cross-site form cannot set it, which blocks CSRF on top of SameSite).
func (a *Auth) require(h http.HandlerFunc) http.HandlerFunc {
	return a.requireWithUser(func(w http.ResponseWriter, r *http.Request, _ string) {
		h(w, r)
	})
}

func (a *Auth) requireWithUser(h func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		username := a.currentUser(r)
		if username == "" {
			writeErr(w, http.StatusUnauthorized, "Sign in to continue.")
			return
		}
		if r.Method != http.MethodGet && r.Header.Get("X-Requested-With") != "nook" {
			writeErr(w, http.StatusForbidden, "Missing request header.")
			return
		}
		h(w, r, username)
	}
}

func (a *Auth) status(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	setup := a.rec == nil
	a.mu.Unlock()
	u := a.currentUser(r)
	writeJSON(w, 200, map[string]any{"setup_needed": setup, "logged_in": u != "", "user": u})
}

type creds struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (a *Auth) setup(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Requested-With") != "nook" {
		writeErr(w, 403, "Missing request header.")
		return
	}
	var c creds
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&c) != nil ||
		strings.TrimSpace(c.Username) == "" || len(c.Password) < 8 {
		writeErr(w, 400, "Choose a username and a password of at least 8 characters.")
		return
	}
	a.mu.Lock()
	if a.rec != nil {
		a.mu.Unlock()
		writeErr(w, 409, "An account already exists.")
		return
	}
	salt := randHex(16)
	rec := &userRecord{
		Username: strings.TrimSpace(c.Username), Salt: salt, Secret: randHex(32),
		Hash: hex.EncodeToString(pbkdf2SHA256([]byte(c.Password), []byte(salt), pbkdf2Iters, 32)),
	}
	b, _ := json.Marshal(rec)
	if err := os.WriteFile(a.path, b, 0o600); err != nil {
		a.mu.Unlock()
		writeErr(w, 500, "Could not save the account.")
		return
	}
	a.rec = rec
	a.mu.Unlock()
	warning := a.syncSambaPassword(rec.Username, c.Password)
	a.issue(w, r, rec.Username)
	response := map[string]string{"user": rec.Username}
	if warning != "" {
		response["samba_warning"] = warning
	}
	writeJSON(w, 200, response)
}

func clientIP(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return h
}

func (a *Auth) login(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Requested-With") != "nook" {
		writeErr(w, 403, "Missing request header.")
		return
	}
	ip := clientIP(r)
	a.mu.Lock()
	rec := a.rec
	recent := a.fails[ip][:0]
	for _, t := range a.fails[ip] {
		if time.Since(t) < failWindow {
			recent = append(recent, t)
		}
	}
	a.fails[ip] = recent
	locked := len(recent) >= maxFails
	a.mu.Unlock()
	if locked {
		writeErr(w, 429, "Too many attempts. Try again in a few minutes.")
		return
	}
	var c creds
	if rec == nil || json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&c) != nil {
		writeErr(w, 400, "Invalid request.")
		return
	}
	got := hex.EncodeToString(pbkdf2SHA256([]byte(c.Password), []byte(rec.Salt), pbkdf2Iters, 32))
	userOK := subtle.ConstantTimeCompare([]byte(c.Username), []byte(rec.Username)) == 1
	passOK := subtle.ConstantTimeCompare([]byte(got), []byte(rec.Hash)) == 1
	if !userOK || !passOK {
		a.mu.Lock()
		a.fails[ip] = append(a.fails[ip], time.Now())
		a.mu.Unlock()
		writeErr(w, 401, "Wrong username or password.")
		return
	}
	warning := a.syncSambaPassword(rec.Username, c.Password)
	a.issue(w, r, rec.Username)
	response := map[string]string{"user": rec.Username}
	if warning != "" {
		response["samba_warning"] = warning
	}
	writeJSON(w, 200, response)
}

func (a *Auth) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	writeJSON(w, 200, map[string]bool{"ok": true})
}
