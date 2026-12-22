package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Carvelog is a separate app that shares this server. Unlike ReelPlay, its APK isn't baked into
// the image: it is uploaded to the volume, so neither app's release disturbs the other.
//
//	GET  /carvelog/             download page
//	GET  /carvelog/latest.json  manifest the app checks
//	GET  /carvelog/Carvelog-N.apk
//	POST /carvelog/report       feedback and crash reports
//	GET  /carvelog/reports      reading them, after signing in with CARVELOG_KEY
//	PUT  /carvelog/release      publishing, with "Authorization: Bearer CARVELOG_KEY"
type carvelog struct {
	dir string // on the volume; empty means switched off
	key string
	in  *reports // receives and stores reports, with its own folder and rate limit
	mu  sync.Mutex
}

const (
	maxCarvelogAPK     = 60 << 20
	maxCarvelogReports = 2000
)

var reportID = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}-[0-9a-f]{8}$`)

func newCarvelog(dir, key string) *carvelog {
	c := &carvelog{key: key}
	if dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			log.Printf("carvelog: can't use %s (%v); switched off", dir, err)
		} else {
			c.dir = dir
		}
	}
	sub := ""
	if c.dir != "" {
		sub = filepath.Join(c.dir, "reports")
	}
	c.in = newReports(sub, key)
	return c
}

func (c *carvelog) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /carvelog", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/carvelog/", http.StatusFound)
	})
	mux.HandleFunc("GET /carvelog/{$}", c.page)
	mux.HandleFunc("GET /carvelog/latest.json", c.latest)
	mux.HandleFunc("GET /carvelog/{file}", c.apk)
	mux.HandleFunc("PUT /carvelog/release", c.publish)
	mux.HandleFunc("POST /carvelog/report", c.receive)
	mux.HandleFunc("GET /carvelog/reports", c.list)
	mux.HandleFunc("POST /carvelog/reports/login", c.login)
	mux.HandleFunc("GET /carvelog/reports/{id}", c.show)
	mux.HandleFunc("POST /carvelog/reports/{id}/delete", c.remove)
}

func (c *carvelog) manifest() (Manifest, []byte, error) {
	var m Manifest
	if c.dir == "" {
		return m, nil, os.ErrNotExist
	}
	raw, err := os.ReadFile(filepath.Join(c.dir, "latest.json"))
	if err == nil {
		err = json.Unmarshal(raw, &m)
	}
	return m, raw, err
}

func (c *carvelog) latest(w http.ResponseWriter, r *http.Request) {
	_, raw, err := c.manifest()
	if err != nil {
		http.Error(w, "no release yet", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(raw)
}

// apk serves only the file the manifest names.
func (c *carvelog) apk(w http.ResponseWriter, r *http.Request) {
	m, _, err := c.manifest()
	if err != nil || r.PathValue("file") != m.APK {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(filepath.Join(c.dir, m.APK))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.android.package-archive")
	w.Header().Set("Content-Disposition", `attachment; filename="`+m.APK+`"`)
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, m.APK, st.ModTime(), f)
}

func (c *carvelog) hasKey(given string) bool {
	return c.key != "" && subtle.ConstantTimeCompare([]byte(given), []byte(c.key)) == 1
}

// publish takes the APK as the body and its details as query values. The upload is checked against
// the sender's SHA-256 and replaces the live release only once it is complete.
func (c *carvelog) publish(w http.ResponseWriter, r *http.Request) {
	if c.dir == "" || !c.hasKey(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")) {
		http.Error(w, "not allowed", http.StatusForbidden)
		return
	}
	q := r.URL.Query()
	code, err := strconv.Atoi(q.Get("versionCode"))
	name := q.Get("versionName")
	if err != nil || code <= 0 || name == "" || len(name) > 20 {
		http.Error(w, "versionCode and versionName are needed", http.StatusBadRequest)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	old, _, oldErr := c.manifest()
	if oldErr == nil && code < old.VersionCode {
		http.Error(w, fmt.Sprintf("version %d is already live", old.VersionCode), http.StatusConflict)
		return
	}
	t, err := os.CreateTemp(c.dir, "upload-")
	if err != nil {
		http.Error(w, "can't store it", http.StatusInternalServerError)
		return
	}
	defer os.Remove(t.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(t, h), http.MaxBytesReader(w, r.Body, maxCarvelogAPK))
	if cerr := t.Close(); err == nil {
		err = cerr
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if err != nil || !strings.EqualFold(sum, q.Get("sha256")) {
		http.Error(w, "upload incomplete or changed on the way", http.StatusBadRequest)
		return
	}
	// The name includes the content, so re-publishing a version never mixes two files.
	m := Manifest{VersionCode: code, VersionName: name, APK: fmt.Sprintf("Carvelog-%d-%s.apk", code, sum[:8]), SHA256: sum, Size: n,
		Notes: clip(q.Get("notes"), 2000), PublishedAt: time.Now().UTC().Format("2006-01-02")}
	raw, _ := json.MarshalIndent(m, "", "  ")
	tmp := filepath.Join(c.dir, "latest.tmp")
	if err = os.Rename(t.Name(), filepath.Join(c.dir, m.APK)); err == nil {
		if err = os.WriteFile(tmp, raw, 0o600); err == nil {
			err = os.Rename(tmp, filepath.Join(c.dir, "latest.json"))
		}
	}
	if err != nil {
		http.Error(w, "can't store it", http.StatusInternalServerError)
		return
	}
	if oldErr == nil && old.APK != m.APK {
		os.Remove(filepath.Join(c.dir, filepath.Base(old.APK)))
	}
	log.Printf("carvelog: published %s (%d)", name, code)
	w.Write(raw)
}

// receive stores a report, keeping the total bounded so strangers can't fill the shared volume.
func (c *carvelog) receive(w http.ResponseWriter, r *http.Request) {
	if c.in.dir != "" {
		if f, _ := os.ReadDir(c.in.dir); len(f) >= maxCarvelogReports {
			http.Error(w, "report box is full", http.StatusInsufficientStorage)
			return
		}
	}
	c.in.receive(w, r)
}

// ---- reading reports ----

func (c *carvelog) session() string {
	h := hmac.New(sha256.New, []byte(c.key))
	h.Write([]byte("carvelog reports"))
	return hex.EncodeToString(h.Sum(nil))
}

func (c *carvelog) signedIn(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Robots-Tag", "noindex")
	if k, err := r.Cookie("carvelog"); err == nil && c.key != "" && subtle.ConstantTimeCompare([]byte(k.Value), []byte(c.session())) == 1 {
		return true
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	carvelogTmpl.ExecuteTemplate(w, "login", c.key != "")
	return false
}

func (c *carvelog) login(w http.ResponseWriter, r *http.Request) {
	// Shares the report limiter, under its own name, so the key can't be guessed quickly.
	if !c.in.allow("login "+clientIP(r), time.Now()) {
		http.Error(w, "too many tries, wait an hour", http.StatusTooManyRequests)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if c.hasKey(strings.TrimSpace(r.PostFormValue("key"))) {
		http.SetCookie(w, &http.Cookie{Name: "carvelog", Value: c.session(), Path: "/carvelog/", MaxAge: 30 * 86400, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
	}
	http.Redirect(w, r, "/carvelog/reports", http.StatusSeeOther)
}

func (c *carvelog) list(w http.ResponseWriter, r *http.Request) {
	if !c.signedIn(w, r) {
		return
	}
	var all []Report
	if c.in.dir != "" {
		files, _ := os.ReadDir(c.in.dir)
		sort.Slice(files, func(i, j int) bool { return files[i].Name() > files[j].Name() })
		for _, f := range files {
			if len(all) == reportsListSize {
				break
			}
			if rep, err := c.in.load(f.Name()); err == nil {
				all = append(all, rep)
			}
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	carvelogTmpl.ExecuteTemplate(w, "list", all)
}

func (c *carvelog) show(w http.ResponseWriter, r *http.Request) {
	if !c.signedIn(w, r) {
		return
	}
	id := r.PathValue("id")
	if !reportID.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	rep, err := c.in.load(id + ".json")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	carvelogTmpl.ExecuteTemplate(w, "show", rep)
}

func (c *carvelog) remove(w http.ResponseWriter, r *http.Request) {
	if !c.signedIn(w, r) {
		return
	}
	if id := r.PathValue("id"); reportID.MatchString(id) {
		os.Remove(filepath.Join(c.in.dir, id+".json"))
	}
	http.Redirect(w, r, "/carvelog/reports", http.StatusSeeOther)
}

func (c *carvelog) page(w http.ResponseWriter, r *http.Request) {
	m, _, err := c.manifest()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Robots-Tag", "noindex")
	carvelogTmpl.ExecuteTemplate(w, "page", map[string]any{"Ready": err == nil, "M": m, "MB": fmt.Sprintf("%.1f", float64(m.Size)/1e6)})
}

// nonce-free: no scripts anywhere on these pages, and html/template escapes everything reported.
var carvelogTmpl = template.Must(template.New("carvelog").Parse(`
{{define "head"}}<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><meta name="robots" content="noindex">
<style>:root{color-scheme:dark}body{margin:0;background:#0d1517;color:#e9f0ed;font:17px/1.55 system-ui,sans-serif}main{max-width:620px;margin:0 auto;padding:56px 20px 80px}h1{font-size:40px;line-height:1.1;margin:0 0 12px}h2{font-size:20px;margin:40px 0 8px}
p{margin:0 0 14px}.m{color:#9fb2b2;font-size:15px}a{color:#62c2c9}.b,button{display:inline-block;background:#f47a4b;color:#1c0f09;border:0;border-radius:12px;padding:14px 24px;font:600 17px system-ui,sans-serif;text-decoration:none;cursor:pointer}
input{background:#172326;color:inherit;border:1px solid #2c3d40;border-radius:12px;padding:13px;font:inherit;width:100%;box-sizing:border-box;margin:0 0 14px}pre{white-space:pre-wrap;overflow-wrap:anywhere;background:#172326;border-radius:12px;padding:16px;font-size:14px}li{margin:0 0 8px}.r{display:block;padding:14px 0;border-top:1px solid #2c3d40;color:inherit;text-decoration:none;overflow-wrap:anywhere}</style>{{end}}
{{define "page"}}{{template "head"}}<title>Carvelog</title></head><body><main><h1>Carvelog</h1><p>Records your ski and snowboard days, sorts lifts from runs, and shows what nearby resorts are like. Free, with no account or adverts.</p>
{{if .Ready}}<p style="margin-top:26px"><a class="b" href="/carvelog/{{.M.APK}}">Download for Android</a></p><p class="m">Version {{.M.VersionName}}, {{.MB}} MB, {{.M.PublishedAt}}. Needs Android 8 or later.</p>
<h2>Installing</h2><ol><li>Open the downloaded file on your phone.</li><li>If Android asks, allow your browser to install apps.</li><li>To update later, download again and install over the top. Your days are kept.</li></ol>{{if .M.Notes}}<h2>New in this version</h2><pre>{{.M.Notes}}</pre>{{end}}
<h2>Your data</h2><p>Recorded days and health readings stay on your phone. Feedback and crash reports are sent only when you choose to.</p>{{else}}<p class="m">The first version isn't ready yet. Check back soon.</p>{{end}}</main></body></html>{{end}}
{{define "login"}}{{template "head"}}<title>Carvelog reports</title></head><body><main><h1>Reports</h1>{{if .}}<form method="post" action="/carvelog/reports/login"><p><label for="k">Owner's key</label></p><input id="k" type="password" name="key" autocomplete="current-password" required><button>Sign in</button></form>{{else}}<p>Set CARVELOG_KEY on the server to read reports.</p>{{end}}</main></body></html>{{end}}
{{define "list"}}{{template "head"}}<title>Carvelog reports</title></head><body><main><h1>Reports</h1>{{range .}}<a class="r" href="/carvelog/reports/{{.ID}}"><b>{{.Kind}}</b> {{.Summary}}<br><span class="m">{{.Received.Format "2 Jan 2006 15:04"}} UTC, version {{.VersionName}}</span></a>{{else}}<p class="m">Nothing yet. Feedback and crash reports appear here.</p>{{end}}</main></body></html>{{end}}
{{define "show"}}{{template "head"}}<title>Carvelog report</title></head><body><main><p><a href="/carvelog/reports">All reports</a></p><h2>{{.Kind}}, version {{.VersionName}}</h2><p class="m">{{.Received.Format "2 Jan 2006 15:04"}} UTC</p><pre>{{.Text}}</pre><form method="post" action="/carvelog/reports/{{.ID}}/delete"><button>Delete report</button></form></main></body></html>{{end}}
`))

// keyFor is used by tests to make a throwaway key.
func keyFor() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}
