package gitfab

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTrustedGitLabHost(t *testing.T) {
	t.Setenv("GITFAB_GITLAB_HOSTS", "git.corp.example, other.example:8443")
	for host, want := range map[string]bool{
		"gitlab.com":         true,
		"GitLab.com":         true,
		"gitlab.com:443":     true,
		"git.corp.example":   true,
		"other.example:8443": true,
		"evil.example":       false,
		"gitlab.evil.com":    false,
		"gitlab.com.evil.io": false,
	} {
		if got := trustedGitLabHost(host); got != want {
			t.Errorf("trustedGitLabHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestSanitizeLog(t *testing.T) {
	if got := sanitizeLog("a\x1b[31mred\x1b]0;x\x07\tb\r"); got != "a[31mred]0;x\tb" {
		t.Errorf("got %q", got)
	}
}

func TestGlGetSendsTokenOnlyToTrustedHosts(t *testing.T) {
	var got string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("PRIVATE-TOKEN")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	old := glClient
	glClient = &http.Client{Transport: srv.Client().Transport, CheckRedirect: old.CheckRedirect}
	defer func() { glClient = old }()
	host := strings.TrimPrefix(srv.URL, "https://")

	t.Setenv("GITFAB_GITLAB_HOSTS", "")
	resp, err := glGet(context.Background(), host, "/x", "secret")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got != "" {
		t.Fatalf("token sent to untrusted host: %q", got)
	}

	t.Setenv("GITFAB_GITLAB_HOSTS", host)
	resp, err = glGet(context.Background(), host, "/x", "secret")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got != "secret" {
		t.Fatalf("token not sent to allow-listed host, got %q", got)
	}
}

func TestHTTPClientsHaveDefaultTimeout(t *testing.T) {
	if ghClient.Timeout <= 0 {
		t.Error("ghClient has no Timeout")
	}
	if glClient.Timeout <= 0 {
		t.Error("glClient has no Timeout")
	}
}

func stalledServer(t *testing.T, tls bool) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	var srv *httptest.Server
	if tls {
		srv = httptest.NewTLSServer(h)
	} else {
		srv = httptest.NewServer(h)
	}
	t.Cleanup(func() { close(release); srv.Close() })
	return srv
}

func TestFetchWorkflowRunsTimesOutOnStalledServer(t *testing.T) {
	srv := stalledServer(t, false)
	oldC, oldB := ghClient, ghAPIBase
	ghClient = &http.Client{Timeout: 100 * time.Millisecond}
	ghAPIBase = srv.URL
	defer func() { ghClient, ghAPIBase = oldC, oldB }()

	start := time.Now()
	_, err := fetchWorkflowRuns(context.Background(), "o", "r", "", "")
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("took too long: %v", time.Since(start))
	}
}

func TestGhGetTimesOutOnStalledServer(t *testing.T) {
	srv := stalledServer(t, false)
	old := ghClient
	ghClient = &http.Client{Timeout: 100 * time.Millisecond}
	defer func() { ghClient = old }()

	if _, err := ghGet(context.Background(), srv.URL, ""); err == nil {
		t.Fatal("expected timeout error")
	}
}

func TestGlGetTimesOutOnStalledServer(t *testing.T) {
	srv := stalledServer(t, true)
	old := glClient
	glClient = &http.Client{Transport: srv.Client().Transport, CheckRedirect: old.CheckRedirect, Timeout: 100 * time.Millisecond}
	defer func() { glClient = old }()

	start := time.Now()
	_, err := glGet(context.Background(), strings.TrimPrefix(srv.URL, "https://"), "/x", "")
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("took too long: %v", time.Since(start))
	}
}
