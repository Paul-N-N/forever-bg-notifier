package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Updates come from this project's public GitHub releases. See
// "Updates" in SPEC.md.

const (
	releaseRepo = "Paul-N-N/forever-bg-notifier"
	releaseZip  = "companion-windows-amd64.zip"
	releaseExe  = "forever-bg-notifier-companion.exe"
	releaseSums = "SHA256SUMS"
)

// githubSource reads the latest release from api, whose files must be
// under downloads.
func githubSource(client *http.Client, api, downloads string) *updateSource {
	get := func(address string, limit int64) ([]byte, error) {
		req, err := http.NewRequest(http.MethodGet, address, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "ForeverBGNotifier-companion/"+companionVersion)
		resp, err := client.Do(req)
		if err != nil {
			return nil, errors.New(withoutURL(err))
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("GitHub answered HTTP %d", resp.StatusCode)
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if err == nil && int64(len(raw)) > limit {
			err = errors.New("the file is too large")
		}
		return raw, err
	}
	latest := func() (release, error) {
		raw, err := get(api, 1<<20)
		if err != nil {
			return release{}, err
		}
		var found struct {
			Tag    string `json:"tag_name"`
			Assets []struct {
				Name string `json:"name"`
				URL  string `json:"browser_download_url"`
			} `json:"assets"`
		}
		if err := json.Unmarshal(raw, &found); err != nil || found.Tag == "" {
			return release{}, errors.New("GitHub's answer could not be read")
		}
		files := map[string]string{}
		for _, a := range found.Assets {
			files[a.Name] = a.URL
		}
		return release{strings.TrimPrefix(found.Tag, "v"), func() ([]byte, error) {
			for _, name := range []string{releaseZip, releaseSums} {
				if !strings.HasPrefix(files[name], downloads) {
					return nil, fmt.Errorf("the release has no %s", name)
				}
			}
			sums, err := get(files[releaseSums], 64<<10)
			if err != nil {
				return nil, err
			}
			packed, err := get(files[releaseZip], maxProgramSize)
			if err != nil {
				return nil, err
			}
			return unpackRelease(packed, string(sums))
		}}, nil
	}
	return &updateSource{latest: latest, first: time.Minute, every: 24 * time.Hour}
}

// unpackRelease checks the zip against SHA256SUMS and returns its exe.
func unpackRelease(packed []byte, sums string) ([]byte, error) {
	sum := sha256.Sum256(packed)
	want := ""
	for _, line := range strings.Split(sums, "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[1] == releaseZip {
			want = strings.ToLower(f[0])
		}
	}
	if want != hex.EncodeToString(sum[:]) {
		return nil, fmt.Errorf("%s does not match %s", releaseZip, releaseSums)
	}
	z, err := zip.NewReader(bytes.NewReader(packed), int64(len(packed)))
	if err != nil {
		return nil, err
	}
	f, err := z.Open(releaseExe)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	exe, err := io.ReadAll(io.LimitReader(f, maxProgramSize+1))
	if err == nil && len(exe) > maxProgramSize {
		err = errors.New("the program is too large")
	}
	return exe, err
}

func newUpdateSource() *updateSource {
	client := &http.Client{
		Timeout: 5 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Scheme != "https" || len(via) >= 5 {
				return errors.New("unexpected redirect")
			}
			return nil
		},
	}
	return githubSource(client, "https://api.github.com/repos/"+releaseRepo+"/releases/latest",
		"https://github.com/"+releaseRepo+"/releases/download/")
}
