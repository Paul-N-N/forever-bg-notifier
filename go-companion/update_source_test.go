package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGithubSource(t *testing.T) {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	f, _ := z.Create(releaseExe)
	_, _ = f.Write([]byte("the program"))
	z.Close()
	packed := buf.Bytes()
	good := fmt.Sprintf("%x  other.zip\r\n%x  %s\r\n", 1, sha256.Sum256(packed), releaseZip) // as PowerShell writes it

	sums, elsewhere := good, false
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest":
			base := srv.URL + "/dl/"
			if elsewhere {
				base = srv.URL + "/elsewhere/"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v1.3.0", "assets": []map[string]string{
				{"name": releaseZip, "browser_download_url": base + "a.zip"},
				{"name": releaseSums, "browser_download_url": base + "sums"}}})
		case "/dl/a.zip":
			_, _ = w.Write(packed)
		case "/dl/sums":
			_, _ = w.Write([]byte(sums))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	try := func(api string) (string, error) {
		rel, err := githubSource(srv.Client(), srv.URL+api, srv.URL+"/dl/").latest()
		if err != nil {
			return "", err
		}
		if rel.version != "1.3.0" {
			t.Fatalf("version %q", rel.version)
		}
		exe, err := rel.fetch()
		return string(exe), err
	}
	if exe, err := try("/latest"); err != nil || exe != "the program" {
		t.Fatalf("%q %v", exe, err)
	}
	if _, err := try("/missing"); err == nil {
		t.Fatal("HTTP 404 accepted")
	}
	for _, bad := range []string{"", strings.Replace(good, releaseZip, "x.zip", 1), strings.Repeat("0", 64) + "  " + releaseZip} {
		sums = bad
		if _, err := try("/latest"); err == nil || !strings.Contains(err.Error(), "does not match") {
			t.Fatalf("sums %q: %v", bad, err)
		}
	}
	sums, elsewhere = good, true
	if _, err := try("/latest"); err == nil {
		t.Fatal("files from another place accepted")
	}
}
