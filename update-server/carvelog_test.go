package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestCarvelog(t *testing.T) {
	key := keyFor()
	mux := http.NewServeMux()
	newCarvelog(t.TempDir(), key).routes(mux)
	do := func(method, path, body string, set func(*http.Request)) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if set != nil {
			set(r)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	want := func(w *httptest.ResponseRecorder, code int, what string) {
		t.Helper()
		if w.Code != code {
			t.Fatalf("%s: got %d, want %d: %s", what, w.Code, code, w.Body)
		}
	}
	want(do("GET", "/carvelog/", "", nil), 200, "page before a release")
	want(do("GET", "/carvelog/latest.json", "", nil), 404, "manifest before a release")
	apk := "pretend apk"
	h := sha256.Sum256([]byte(apk))
	sum := hex.EncodeToString(h[:])
	auth := func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+key) }
	rel := func(code, sha string) string {
		return "/carvelog/release?" + url.Values{"versionCode": {code}, "versionName": {"1.1"}, "sha256": {sha}, "notes": {"<b>hi"}}.Encode()
	}
	want(do("PUT", rel("2", sum), apk, nil), 403, "publish without key")
	want(do("PUT", rel("2", "00"), apk, auth), 400, "publish damaged")
	want(do("PUT", rel("2", sum), apk, auth), 200, "publish")
	want(do("PUT", rel("1", sum), apk, auth), 409, "publish older")
	got := do("GET", "/carvelog/Carvelog-2-"+sum[:8]+".apk", "", nil)
	want(got, 200, "download")
	if !bytes.Equal(got.Body.Bytes(), []byte(apk)) {
		t.Fatal("download differs")
	}
	want(do("GET", "/carvelog/other.apk", "", nil), 404, "unknown file")
	if strings.Contains(do("GET", "/carvelog/", "", nil).Body.String(), "<b>hi") {
		t.Fatal("notes not escaped")
	}
	want(do("POST", "/carvelog/report", `{"kind":"feedback","summary":"s","text":"<script>x"}`, nil), 201, "report")
	want(do("POST", "/carvelog/report", `{}`, nil), 400, "empty report")
	want(do("GET", "/carvelog/reports", "", nil), 401, "reports signed out")
	login := func(k string) []*http.Cookie {
		return do("POST", "/carvelog/reports/login", url.Values{"key": {k}}.Encode(), func(r *http.Request) { r.Header.Set("Content-Type", "application/x-www-form-urlencoded") }).Result().Cookies()
	}
	if len(login("wrong")) != 0 {
		t.Fatal("wrong key signed in")
	}
	ck := login(key)[0]
	list := do("GET", "/carvelog/reports", "", func(r *http.Request) { r.AddCookie(ck) })
	want(list, 200, "reports")
	i := strings.Index(list.Body.String(), "/carvelog/reports/2")
	if i < 0 {
		t.Fatal("report missing")
	}
	p := strings.SplitN(list.Body.String()[i:], `"`, 2)[0]
	show := do("GET", p, "", func(r *http.Request) { r.AddCookie(ck) })
	want(show, 200, "one report")
	if strings.Contains(show.Body.String(), "<script>x") {
		t.Fatal("report not escaped")
	}
	want(do("POST", p+"/delete", "", nil), 401, "delete signed out")
	want(do("POST", p+"/delete", "", func(r *http.Request) { r.AddCookie(ck) }), 303, "delete")
	want(do("GET", p, "", func(r *http.Request) { r.AddCookie(ck) }), 404, "deleted")
}
