package gitfab

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseTarget(t *testing.T) {
	cases := []struct {
		in   string
		want Target
		err  bool
	}{
		{in: "owner/repo", want: Target{Platform: PlatformGitHub, Owner: "owner", Repo: "repo"}},
		{in: "github.com/owner/repo", want: Target{Platform: PlatformGitHub, Owner: "owner", Repo: "repo"}},
		{in: "https://github.com/owner/repo/", want: Target{Platform: PlatformGitHub, Owner: "owner", Repo: "repo"}},
		{in: "owner/repo#12", want: Target{Platform: PlatformGitHub, Owner: "owner", Repo: "repo", Number: 12}},
		{in: "owner/repo@feat/x", want: Target{Platform: PlatformGitHub, Owner: "owner", Repo: "repo", Branch: "feat/x"}},
		{in: "gitlab.com/group/sub/proj!7", want: Target{Platform: PlatformGitLab, Host: "gitlab.com", Project: "group/sub/proj", Number: 7}},
		{in: "gitlab.com/group/proj@main", want: Target{Platform: PlatformGitLab, Host: "gitlab.com", Project: "group/proj", Branch: "main"}},
		{in: "owner", err: true},
		{in: "owner/repo/extra", err: true},
		{in: "owner/repo#x", err: true},
		{in: "owner/repo#0", err: true},
		{in: "owner/repo@", err: true},
		{in: "owner/../repo", err: true},
		{in: "gitlab.com/proj", err: true},
		{in: "evil.example/group/proj", err: true}, // not a trusted GitLab host
	}
	for _, c := range cases {
		got, err := ParseTarget(c.in)
		if c.err {
			if err == nil {
				t.Errorf("%q: want error, got %+v", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", c.in, err)
			continue
		}
		c.want.Label = c.in
		if got != c.want {
			t.Errorf("%q: got %+v, want %+v", c.in, got, c.want)
		}
	}
}

// A re-push cancels the older run of the same workflow (concurrency
// cancel-in-progress); only the newest run decides the result.
func TestWaitRunsJudgesOnlyNewestRunPerWorkflow(t *testing.T) {
	now := time.Now()
	older := WorkflowRun{ID: 1, Name: "CI", Event: "pull_request", Status: "in_progress", CreatedAt: now}
	newer := WorkflowRun{ID: 2, Name: "CI", Event: "pull_request", Status: "in_progress", CreatedAt: now.Add(time.Second)}
	cancelled, passed := older, newer
	cancelled.Status, cancelled.Conclusion = "completed", "cancelled"
	passed.Status, passed.Conclusion = "completed", "success"
	ghSeqServer(t, []WorkflowRun{newer, older}, []WorkflowRun{passed, cancelled})

	var out, errOut bytes.Buffer
	defer swapStderr(&errOut)()
	ok, err := WaitRuns(&out, "o", "r", "", "", tick, false, false)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v; the superseded cancelled run must not fail the wait\n%s", ok, err, out.String())
	}
	if !strings.HasSuffix(out.String(), "RESULT: PASS 1/1\n") {
		t.Errorf("want a final RESULT line:\n%s", out.String())
	}
	if strings.Contains(out.String(), "cancelled") {
		t.Errorf("superseded run shown without -history:\n%s", out.String())
	}
}

func TestWaitRunsResultLineNamesFailures(t *testing.T) {
	now := time.Now()
	ghSeqServer(t,
		[]WorkflowRun{{ID: 1, Name: "lint", Status: "in_progress", CreatedAt: now}, {ID: 2, Name: "test", Status: "in_progress", CreatedAt: now}},
		[]WorkflowRun{{ID: 1, Name: "lint", Status: "completed", Conclusion: "failure", CreatedAt: now}, {ID: 2, Name: "test", Status: "completed", Conclusion: "success", CreatedAt: now}})
	var out, errOut bytes.Buffer
	defer swapStderr(&errOut)()
	ok, _ := WaitRuns(&out, "o", "r", "", "", tick, false, false)
	if ok || !strings.HasSuffix(out.String(), "RESULT: FAIL 1/2: lint\n") {
		t.Errorf("ok=%v out:\n%s", ok, out.String())
	}
}

func TestLatestRunsHistoryFlag(t *testing.T) {
	now := time.Now()
	runs := []WorkflowRun{
		{ID: 3, Name: "CI", Event: "push", CreatedAt: now},
		{ID: 2, Name: "CI", Event: "push", CreatedAt: now.Add(-time.Minute)},
		{ID: 1, Name: "CI", Event: "pull_request", CreatedAt: now.Add(-time.Hour)},
	}
	if got := latestRuns(runs); len(got) != 2 || got[0].ID != 3 || got[1].ID != 1 {
		t.Errorf("latestRuns = %+v", got)
	}
	var out bytes.Buffer
	ShowHistory = true
	defer func() { ShowHistory = false }()
	_ = writeRuns(&out, runs, false)
	if strings.Count(out.String(), "\n") != 4 { // header + 3 runs
		t.Errorf("-history should list every run:\n%s", out.String())
	}
}

func TestPrintLogTailUntilStopsAtPostJobCleanup(t *testing.T) {
	log := strings.Join([]string{
		"2026-12-11T16:54:22.0751703Z ##[error]real failure",
		"2026-12-11T16:54:22.0751703Z ##[error]Process completed with exit code 1.",
		"2026-12-11T16:54:22.0751703Z Post job cleanup.",
		"2026-12-11T16:54:22.0751703Z [command]/usr/bin/git config --local --unset-all x",
	}, "\n") + "\n"
	var out bytes.Buffer
	if err := printLogTailUntil(&out, strings.NewReader(log), 30, func(l string) string { return sanitizeLog(stripLogTimestamp(l)) }, isPostJobCleanup); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "real failure") || strings.Contains(out.String(), "git config") || strings.Contains(out.String(), "Post job cleanup") {
		t.Errorf("out:\n%s", out.String())
	}
}

func TestGitHubTokensFallsBackToGhLogin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer gh-login" {
			writeJSON(w, map[string]any{"full_name": "org/private"})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	oldB, oldC, oldGh := ghAPIBase, ghClient, ghAuthToken
	ghAPIBase, ghClient = srv.URL, srv.Client()
	var ghCalls int32
	ghAuthToken = func() string { atomic.AddInt32(&ghCalls, 1); return "gh-login" }
	defer func() { ghAPIBase, ghClient, ghAuthToken = oldB, oldC, oldGh }()

	var errOut bytes.Buffer
	defer swapStderr(&errOut)()
	g := &GitHubTokens{Env: "env-token"}
	if tok := g.For(context.Background(), "org", "private"); tok != "gh-login" {
		t.Errorf("token = %q, want the gh login", tok)
	}
	_ = g.For(context.Background(), "org", "private")
	if n := atomic.LoadInt32(&ghCalls); n != 1 {
		t.Errorf("gh auth token ran %d times, want 1 (memoised)", n)
	}
	if !strings.Contains(errOut.String(), "using gh auth token") {
		t.Errorf("fallback not reported: %q", errOut.String())
	}
}

// Two targets waited on together: the overall exit is the worst result and
// each target's block carries its own RESULT line.
func TestRunTargetsAggregatesWorstExit(t *testing.T) {
	now := time.Now()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conclusion := "success"
		if strings.Contains(r.URL.Path, "/repos/o/bad/") {
			conclusion = "failure"
		}
		writeJSON(w, workflowRunsResponse{WorkflowRuns: []WorkflowRun{{ID: 1, Name: "CI", Status: "completed", Conclusion: conclusion, CreatedAt: now.Add(time.Minute)}}})
	}))
	defer srv.Close()
	oldB, oldC := ghAPIBase, ghClient
	ghAPIBase, ghClient = srv.URL, srv.Client()
	defer func() { ghAPIBase, ghClient = oldB, oldC }()

	good, _ := ParseTarget("o/good")
	bad, _ := ParseTarget("o/bad")
	var out, errOut bytes.Buffer
	defer swapStderr(&errOut)()
	code := RunTargets(&out, []Target{good, bad}, RunOptions{Mode: ModeWait, Interval: tick, Headers: true})
	if code != ExitFailed {
		t.Errorf("exit = %d, want %d\n%s", code, ExitFailed, out.String())
	}
	s := out.String()
	for _, want := range []string{"== o/good", "== o/bad", "RESULT: PASS 1/1", "RESULT: FAIL 1/1: CI", "RESULT: FAIL 1/2 targets: o/bad (fail)"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in:\n%s", want, s)
		}
	}
	if !strings.HasSuffix(s, "RESULT: FAIL 1/2 targets: o/bad (fail)\n") {
		t.Errorf("overall RESULT must be the last line:\n%s", s)
	}

	// JSON: one array, one element per target.
	out.Reset()
	RunTargets(&out, []Target{good, bad}, RunOptions{Mode: ModeOnce, JSON: true})
	var arr []struct {
		Target, Result string
		Data           json.RawMessage
	}
	if err := json.Unmarshal(out.Bytes(), &arr); err != nil || len(arr) != 2 || arr[0].Target != "o/good" || len(arr[1].Data) == 0 {
		t.Errorf("json: err=%v %+v\n%s", err, arr, out.String())
	}
}

func TestRunTargetsErrorIsExit3(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }))
	defer srv.Close()
	oldB, oldC := ghAPIBase, ghClient
	ghAPIBase, ghClient = srv.URL, srv.Client()
	defer func() { ghAPIBase, ghClient = oldB, oldC }()

	tgt, _ := ParseTarget("o/missing#5")
	var out bytes.Buffer
	if code := RunTargets(&out, []Target{tgt}, RunOptions{Mode: ModeOnce}); code != ExitError {
		t.Errorf("exit = %d, want %d", code, ExitError)
	}
	if !strings.Contains(out.String(), "RESULT: ERROR") {
		t.Errorf("out:\n%s", out.String())
	}
}

func TestWorseExit(t *testing.T) {
	if worseExit(ExitNothingWatched, ExitFailed) != ExitFailed || worseExit(ExitFailed, ExitError) != ExitError || worseExit(ExitOK, ExitNothingWatched) != ExitNothingWatched || worseExit(ExitError, ExitOK) != ExitError {
		t.Error("precedence must be error > failed > nothing watched > ok")
	}
}

// A job cancelled before any runner picked it up has no log; -fail says so
// instead of printing the log API's "blob not found" error.
func TestExplainFailureJobThatNeverRan(t *testing.T) {
	start := time.Now().Add(-20 * time.Minute)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/actions/runs"):
			writeJSON(w, workflowRunsResponse{WorkflowRuns: []WorkflowRun{{ID: 9, Name: "CI", Status: "completed", Conclusion: "failure", CreatedAt: start}}})
		case strings.HasSuffix(r.URL.Path, "/runs/9/jobs"):
			writeJSON(w, jobsResponse{Jobs: []job{{ID: 1, Name: "test (macos)", Conclusion: "cancelled", StartedAt: start, CompletedAt: start.Add(15 * time.Minute)}}})
		default:
			t.Errorf("unexpected request %s (the log must not be fetched)", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	oldB, oldC := ghAPIBase, ghClient
	ghAPIBase, ghClient = srv.URL, srv.Client()
	defer func() { ghAPIBase, ghClient = oldB, oldC }()

	var out bytes.Buffer
	if err := ExplainFailure(&out, "o", "r", "", "", 20); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "cancelled after waiting 15m; no runner picked it up") {
		t.Errorf("out:\n%s", out.String())
	}
}

// -current: nothing starts, so the newest finished run of each workflow
// decides (an older failure of the same workflow does not).
func TestWaitRunsJudgeCurrent(t *testing.T) {
	hourAgo := time.Now().Add(-time.Hour)
	cases := []struct {
		name string
		runs []WorkflowRun
		ok   bool
		err  error
		last string
	}{
		{"green", []WorkflowRun{
			{ID: 2, Name: "CI", Status: "completed", Conclusion: "success", CreatedAt: hourAgo},
			{ID: 1, Name: "CI", Status: "completed", Conclusion: "failure", CreatedAt: hourAgo.Add(-time.Minute)},
		}, true, nil, "RESULT: PASS 1/1 (current)\n"},
		{"red", []WorkflowRun{
			{ID: 3, Name: "lint", Status: "completed", Conclusion: "failure", CreatedAt: hourAgo},
			{ID: 2, Name: "test", Status: "completed", Conclusion: "success", CreatedAt: hourAgo},
		}, false, nil, "RESULT: FAIL 1/2: lint (current)\n"},
		{"no runs", nil, false, ErrNothingWatched, "RESULT: NONE\n"},
	}
	JudgeCurrent = true
	defer func() { JudgeCurrent = false }()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ghSeqServer(t, c.runs)
			var out, errOut bytes.Buffer
			defer swapStderr(&errOut)()
			ok, err := WaitRuns(&out, "o", "r", "", "", tick, false, false)
			if ok != c.ok || err != c.err || !strings.HasSuffix(out.String(), c.last) {
				t.Errorf("ok=%v err=%v want ok=%v err=%v; out:\n%s", ok, err, c.ok, c.err, out.String())
			}
		})
	}
}

// Several targets in one repository check its token once and report the
// fallback once.
func TestGitHubTokensConcurrentSameRepo(t *testing.T) {
	var probes int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&probes, 1)
		if r.Header.Get("Authorization") == "Bearer gh-login" {
			writeJSON(w, map[string]any{})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	oldB, oldC, oldGh := ghAPIBase, ghClient, ghAuthToken
	ghAPIBase, ghClient = srv.URL, srv.Client()
	ghAuthToken = func() string { return "gh-login" }
	defer func() { ghAPIBase, ghClient, ghAuthToken = oldB, oldC, oldGh }()

	var errOut syncBuffer
	defer swapStderr(&errOut)()
	g := &GitHubTokens{Env: "env-token"}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = g.For(context.Background(), "org", "private") }()
	}
	wg.Wait()
	if n := strings.Count(errOut.String(), "using gh auth token"); n != 1 {
		t.Errorf("fallback reported %d times, want 1", n)
	}
	if n := atomic.LoadInt32(&probes); n != 2 { // env token once, gh login once
		t.Errorf("probes = %d, want 2", n)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// -fail skips a cancelled run that a newer run of the same workflow replaced,
// and explains the real failure behind it.
func TestExplainFailureSkipsSupersededCancelledRun(t *testing.T) {
	now := time.Now()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/actions/runs"):
			writeJSON(w, workflowRunsResponse{WorkflowRuns: []WorkflowRun{
				{ID: 3, Name: "CI", Event: "push", Status: "in_progress", CreatedAt: now},
				{ID: 2, Name: "CI", Event: "push", Status: "completed", Conclusion: "cancelled", CreatedAt: now.Add(-time.Minute)},
				{ID: 1, Name: "Refresh", Event: "schedule", Status: "completed", Conclusion: "failure", CreatedAt: now.Add(-time.Hour)},
			}})
		case strings.HasSuffix(r.URL.Path, "/runs/1/jobs"):
			writeJSON(w, jobsResponse{Jobs: []job{{ID: 5, Name: "refresh", Conclusion: "failure", RunnerName: "r1", Steps: []jobStep{{Name: "Open PR", Conclusion: "failure"}}}}})
		case strings.HasSuffix(r.URL.Path, "/jobs/5/logs"):
			_, _ = w.Write([]byte("GitHub Actions is not permitted to create pull requests\n"))
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	oldB, oldC := ghAPIBase, ghClient
	ghAPIBase, ghClient = srv.URL, srv.Client()
	defer func() { ghAPIBase, ghClient = oldB, oldC }()

	var out bytes.Buffer
	if err := ExplainFailure(&out, "o", "r", "", "", 20); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Refresh") || !strings.Contains(out.String(), "not permitted") {
		t.Errorf("want the Refresh failure, not the superseded CI run:\n%s", out.String())
	}
}
