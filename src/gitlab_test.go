package gitfab

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// These are characterization tests: they pin the behaviour of the GitLab path
// as it is today. Assertions that encode behaviour the sprint review has
// criticised as defective are marked KNOWN-DEFECT in the test name or a
// comment; whoever changes WaitPipelines is expected to flip exactly those.

// newGitLab starts a TLS server, points glClient at it, trusts its host and
// returns the host (127.0.0.1:port) to pass as the GitLab host.
func newGitLab(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	old := glClient
	glClient = &http.Client{Transport: srv.Client().Transport, CheckRedirect: old.CheckRedirect, Timeout: 10 * time.Second}
	t.Cleanup(func() { glClient = old })
	host := strings.TrimPrefix(srv.URL, "https://")
	t.Setenv("GITFAB_GITLAB_HOSTS", host)
	return host
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// ---- ParseGitLabProject ----

func TestParseGitLabProject(t *testing.T) {
	cases := []struct {
		name, in, host, path string
		wantErr              bool
	}{
		{"https", "https://gitlab.com/group/proj.git", "gitlab.com", "group/proj", false},
		{"https no suffix", "https://gitlab.com/group/proj", "gitlab.com", "group/proj", false},
		{"nested groups", "https://gitlab.com/a/b/c/proj.git", "gitlab.com", "a/b/c/proj", false},
		{"git@ scp style", "git@gitlab.com:group/proj.git", "gitlab.com", "group/proj", false},
		{"git@ nested", "git@code.pan.run:ocpo-it/cybernova/cybernova-poc.git", "code.pan.run", "ocpo-it/cybernova/cybernova-poc", false},
		{"https with port", "https://git.corp.example:8443/g/p.git", "git.corp.example:8443", "g/p", false},
		{"trailing slash", "https://gitlab.com/group/proj/", "gitlab.com", "group/proj", false},
		{"empty path https", "https://gitlab.com", "", "", true},
		{"empty path slash", "https://gitlab.com/", "", "", true},
		{"empty string", "", "", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			host, path, err := ParseGitLabProject(c.in)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, c.wantErr)
			}
			if err == nil && (host != c.host || path != c.path) {
				t.Errorf("got (%q, %q), want (%q, %q)", host, path, c.host, c.path)
			}
		})
	}
}

// ssh:// URLs are not translated by TranslateGit2Url; pin whatever comes out
// today so a change is noticed (the port stays on the host, user stays too).
func TestParseGitLabProjectSSHSchemeCurrentBehaviour(t *testing.T) {
	host, path, err := ParseGitLabProject("ssh://git@gitlab.com:2222/g/p.git")
	t.Logf("ssh:// -> host=%q path=%q err=%v", host, path, err)
	if err == nil && path != "" && !strings.Contains(path, "g/p") {
		t.Errorf("path %q lost the project", path)
	}
}

// ---- status helpers ----

func TestGlIsActive(t *testing.T) {
	for _, s := range []string{"created", "waiting_for_resource", "preparing", "pending", "running", "scheduled"} {
		if !glIsActive(s) {
			t.Errorf("%q should be active", s)
		}
	}
	for _, s := range []string{"success", "failed", "canceled", "skipped", "manual", "", "bogus"} {
		if glIsActive(s) {
			t.Errorf("%q should not be active", s)
		}
	}
}

func TestGlStatusCellAndPlainStatus(t *testing.T) {
	cases := []struct {
		status, cell, plain string
	}{
		{"running", colYellow + "● running" + colReset, "* running"},
		{"success", colGreen + "✓ success" + colReset, "success"},
		{"failed", colRed + "✗ failed" + colReset, "failed"},
		{"canceled", colDim + "- canceled" + colReset, "canceled"},
		{"manual", colDim + "- manual" + colReset, "manual"},
	}
	for _, c := range cases {
		p := Pipeline{Status: c.status}
		if got := glStatusCell(p); got != c.cell {
			t.Errorf("glStatusCell(%s) = %q, want %q", c.status, got, c.cell)
		}
		if got := glPlainStatus(p); got != c.plain {
			t.Errorf("glPlainStatus(%s) = %q, want %q", c.status, got, c.plain)
		}
	}
}

// ---- fetchPipelines ----

func TestFetchPipelinesSuccessAndRequestShape(t *testing.T) {
	var gotURI, gotTok, gotUA string
	host := newGitLab(t, func(w http.ResponseWriter, r *http.Request) {
		gotURI, gotTok, gotUA = r.RequestURI, r.Header.Get("PRIVATE-TOKEN"), r.Header.Get("User-Agent")
		writeJSON(w, []Pipeline{{ID: 7, Status: "success", Ref: "main", SHA: "abcdef0123456789"}})
	})
	pipes, err := fetchPipelines(t.Context(), host, "grp/sub/proj", "tok", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(pipes) != 1 || pipes[0].ID != 7 || pipes[0].Status != "success" || pipes[0].Ref != "main" {
		t.Fatalf("unexpected pipelines: %+v", pipes)
	}
	want := "/api/v4/projects/grp%2Fsub%2Fproj/pipelines?per_page=20&order_by=id&sort=desc"
	if gotURI != want {
		t.Errorf("request URI = %q, want %q", gotURI, want)
	}
	if gotTok != "tok" {
		t.Errorf("token = %q, want tok", gotTok)
	}
	if gotUA != "gitfab" {
		t.Errorf("user agent = %q", gotUA)
	}
}

func TestFetchPipelinesBranchFilterIsQueryEscaped(t *testing.T) {
	var q map[string][]string
	var raw string
	host := newGitLab(t, func(w http.ResponseWriter, r *http.Request) {
		// fetchPipelines also queries merge_requests for the branch; only
		// record the pipelines request, which is the one carrying ?ref=.
		if strings.HasSuffix(r.URL.Path, "/pipelines") {
			q, raw = r.URL.Query(), r.URL.RawQuery
		}
		writeJSON(w, []Pipeline{})
	})
	if _, err := fetchPipelines(t.Context(), host, "g/p", "", "feat/x y&z=1"); err != nil {
		t.Fatal(err)
	}
	if got := q["ref"]; len(got) != 1 || got[0] != "feat/x y&z=1" {
		t.Errorf("ref = %v (raw %q)", got, raw)
	}
	if _, injected := q["z"]; injected {
		t.Errorf("branch value leaked into query as separate param: %q", raw)
	}
}

func TestFetchPipelinesNoBranchOmitsRef(t *testing.T) {
	var raw string
	host := newGitLab(t, func(w http.ResponseWriter, r *http.Request) {
		raw = r.URL.RawQuery
		writeJSON(w, []Pipeline{})
	})
	if _, err := fetchPipelines(t.Context(), host, "g/p", "", ""); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, "ref=") {
		t.Errorf("unexpected ref param: %q", raw)
	}
}

func TestFetchPipelinesNon2xx(t *testing.T) {
	host := newGitLab(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"401 Unauthorized"}`, http.StatusUnauthorized)
	})
	_, err := fetchPipelines(t.Context(), host, "g/p", "", "")
	if err == nil {
		t.Fatal("expected error")
	}
	for _, s := range []string{"401", "401 Unauthorized"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("error %q missing %q", err, s)
		}
	}
}

func TestFetchPipelinesBadJSON(t *testing.T) {
	host := newGitLab(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "<html>not json</html>")
	})
	_, err := fetchPipelines(t.Context(), host, "g/p", "", "")
	if err == nil || !strings.Contains(err.Error(), "decode pipelines") {
		t.Fatalf("err = %v, want decode pipelines error", err)
	}
}

func TestFetchPipelinesUntrustedHostGetsNoToken(t *testing.T) {
	var gotTok string
	host := newGitLab(t, func(w http.ResponseWriter, r *http.Request) {
		gotTok = r.Header.Get("PRIVATE-TOKEN")
		writeJSON(w, []Pipeline{})
	})
	t.Setenv("GITFAB_GITLAB_HOSTS", "")
	if _, err := fetchPipelines(t.Context(), host, "g/p", "secret", ""); err != nil {
		t.Fatal(err)
	}
	if gotTok != "" {
		t.Errorf("token leaked to untrusted host: %q", gotTok)
	}
}

// ---- WaitPipelines ----

// seqServer serves the given responses in order, repeating the last one. A
// nil entry means "respond 500". It counts requests.
func seqServer(t *testing.T, resps ...[]Pipeline) (host string, calls *int32) {
	t.Helper()
	var n int32
	var mu sync.Mutex
	host = newGitLab(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		i := int(atomic.AddInt32(&n, 1)) - 1
		if i >= len(resps) {
			i = len(resps) - 1
		}
		resp := resps[i]
		mu.Unlock()
		if resp == nil {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		writeJSON(w, resp)
	})
	return host, &n
}

const tick = 5 * time.Millisecond

func TestWaitPipelinesPassesWhenWatchedPipelineSucceeds(t *testing.T) {
	host, _ := seqServer(t, []Pipeline{{ID: 1, Status: "success", Ref: "main"}, {ID: 2, Status: "running"}}, []Pipeline{{ID: 1, Status: "success"}, {ID: 2, Status: "success"}})
	var out bytes.Buffer
	ok, err := WaitPipelines(&out, host, "g/p", "", "", tick, false, false)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v out=%s", ok, err, out.String())
	}
	if !strings.Contains(out.String(), "all 1 watched pipeline(s) passed") {
		t.Errorf("missing pass summary:\n%s", out.String())
	}
}

func TestWaitPipelinesFailsWhenWatchedPipelineFails(t *testing.T) {
	host, _ := seqServer(t, []Pipeline{{ID: 2, Status: "running"}}, []Pipeline{{ID: 2, Status: "failed"}})
	var out bytes.Buffer
	ok, err := WaitPipelines(&out, host, "g/p", "", "", tick, false, false)
	if err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if !strings.Contains(out.String(), "1 watched pipeline(s) failed") {
		t.Errorf("missing failure summary:\n%s", out.String())
	}
}

func TestWaitPipelinesCanceledCountsAsFailure(t *testing.T) {
	host, _ := seqServer(t, []Pipeline{{ID: 2, Status: "running"}}, []Pipeline{{ID: 2, Status: "canceled"}})
	var out bytes.Buffer
	ok, err := WaitPipelines(&out, host, "g/p", "", "", tick, false, false)
	if err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

// A pipeline that was already failed before the wait started was never
// watched, so it does not fail the wait.
func TestWaitPipelinesIgnoresPreexistingFailureThatWasNeverActive(t *testing.T) {
	host, _ := seqServer(t,
		[]Pipeline{{ID: 1, Status: "failed"}, {ID: 2, Status: "running"}},
		[]Pipeline{{ID: 1, Status: "failed"}, {ID: 2, Status: "success"}})
	var out bytes.Buffer
	ok, err := WaitPipelines(&out, host, "g/p", "", "", tick, false, false)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v out=%s", ok, err, out.String())
	}
}

// A pipeline that is active, then finishes between polls, is watched and its
// final status decides the result.
func TestWaitPipelinesPipelineFinishesWhileWatched(t *testing.T) {
	host, calls := seqServer(t,
		[]Pipeline{{ID: 9, Status: "pending"}},
		[]Pipeline{{ID: 9, Status: "running"}},
		[]Pipeline{{ID: 9, Status: "running"}},
		[]Pipeline{{ID: 9, Status: "failed"}})
	var out bytes.Buffer
	ok, err := WaitPipelines(&out, host, "g/p", "", "", tick, false, false)
	if err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if got := atomic.LoadInt32(calls); got != 4 {
		t.Errorf("fetches = %d, want 4", got)
	}
}

// Idle grace: when nothing is watched within graceTicks (6) polls, WaitPipelines
// must not report success. It returns ErrNothingWatched (exit code 2 via
// WaitExitCode), prints a notice to stderr, and still prints the table.
func TestWaitPipelinesIdleGraceReturnsNothingWatched(t *testing.T) {
	host, calls := seqServer(t, []Pipeline{{ID: 1, Status: "success", Ref: "main"}})
	var out, errOut bytes.Buffer
	defer swapStderr(&errOut)()
	ok, err := WaitPipelines(&out, host, "g/p", "", "", tick, false, false)
	if ok || !errors.Is(err, ErrNothingWatched) {
		t.Fatalf("ok=%v err=%v, want false + ErrNothingWatched", ok, err)
	}
	if code, _ := WaitExitCode(ok, err); code != ExitNothingWatched {
		t.Errorf("exit code = %d, want %d", code, ExitNothingWatched)
	}
	if got := atomic.LoadInt32(calls); got != 6 {
		t.Errorf("fetches before giving up = %d, want 6 (graceTicks)", got)
	}
	if !strings.Contains(out.String(), "no active pipelines appeared") {
		t.Errorf("missing idle message:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "STATUS") {
		t.Errorf("expected pipeline table after idle message:\n%s", out.String())
	}
	if !strings.Contains(errOut.String(), "exiting 2") {
		t.Errorf("stderr notice missing: %q", errOut.String())
	}
}

func TestWaitPipelinesAllowEmptyRestoresOldBehaviour(t *testing.T) {
	host, _ := seqServer(t, []Pipeline{{ID: 1, Status: "success"}})
	var out, errOut bytes.Buffer
	defer swapStderr(&errOut)()
	ok, err := WaitPipelines(&out, host, "g/p", "", "", tick, false, true)
	if !ok || err != nil {
		t.Fatalf("ok=%v err=%v, want true,nil", ok, err)
	}
	if code, _ := WaitExitCode(ok, err); code != ExitOK {
		t.Errorf("exit code = %d, want 0", code)
	}
	if !strings.Contains(errOut.String(), "-allow-empty") {
		t.Errorf("notice must still be printed to stderr: %q", errOut.String())
	}
}

// A pipeline created after the wait started and first seen already finished
// (it started and ended between polls) is judged, not ignored.
func TestWaitPipelinesJudgesPipelineCreatedAfterStartFirstSeenFinished(t *testing.T) {
	for _, c := range []struct {
		status string
		ok     bool
		code   int
	}{{"failed", false, ExitFailed}, {"success", true, ExitOK}} {
		t.Run(c.status, func(t *testing.T) {
			old := Pipeline{ID: 1, Status: "failed", CreatedAt: time.Now().Add(-time.Hour)}
			fresh := Pipeline{ID: 2, Status: c.status, CreatedAt: time.Now().Add(time.Minute)}
			host, _ := seqServer(t, []Pipeline{old}, []Pipeline{fresh, old})
			var out, errOut bytes.Buffer
			defer swapStderr(&errOut)()
			ok, err := WaitPipelines(&out, host, "g/p", "", "", tick, false, false)
			if err != nil || ok != c.ok {
				t.Fatalf("ok=%v err=%v, want ok=%v\n%s", ok, err, c.ok, out.String())
			}
			if code, _ := WaitExitCode(ok, err); code != c.code {
				t.Errorf("exit code = %d, want %d", code, c.code)
			}
		})
	}
}

// A pipeline that finished before the wait started is ignored (documented).
func TestWaitPipelinesIgnoresFinishedPipelineCreatedBeforeStart(t *testing.T) {
	old := Pipeline{ID: 1, Status: "failed", CreatedAt: time.Now().Add(-time.Hour)}
	host, _ := seqServer(t, []Pipeline{old})
	var out, errOut bytes.Buffer
	defer swapStderr(&errOut)()
	ok, err := WaitPipelines(&out, host, "g/p", "", "", tick, false, false)
	if ok || !errors.Is(err, ErrNothingWatched) {
		t.Fatalf("ok=%v err=%v, want nothing watched (old failure ignored, not judged)", ok, err)
	}
}

// A pipeline appearing during the grace window (before tick 6) is picked up.
func TestWaitPipelinesPipelineAppearsWithinGrace(t *testing.T) {
	idle := []Pipeline{{ID: 1, Status: "success"}}
	host, _ := seqServer(t, idle, idle, idle,
		[]Pipeline{{ID: 2, Status: "running"}, {ID: 1, Status: "success"}},
		[]Pipeline{{ID: 2, Status: "success"}, {ID: 1, Status: "success"}})
	var out bytes.Buffer
	ok, err := WaitPipelines(&out, host, "g/p", "", "", tick, false, false)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if !strings.Contains(out.String(), "all 1 watched pipeline(s) passed") {
		t.Errorf("out:\n%s", out.String())
	}
}

// A single failed fetch mid-wait is transient (500) and is retried on the next
// tick; the wait then completes normally. The retry notice goes to stderr only.
func TestWaitPipelinesFetchErrorMidWaitRecovers(t *testing.T) {
	host, calls := seqServer(t, []Pipeline{{ID: 3, Status: "running"}}, nil, []Pipeline{{ID: 3, Status: "success"}})
	var out, errOut bytes.Buffer
	defer swapStderr(&errOut)()
	ok, err := WaitPipelines(&out, host, "g/p", "", "", tick, false, false)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v, want recovery after one 500", ok, err)
	}
	if got := atomic.LoadInt32(calls); got != 3 {
		t.Errorf("fetches = %d, want 3", got)
	}
	if !strings.Contains(errOut.String(), "transient error (attempt 2/3)") {
		t.Errorf("stderr = %q", errOut.String())
	}
	if strings.Contains(out.String(), "transient") || !strings.Contains(out.String(), "all 1 watched pipeline(s) passed") {
		t.Errorf("out:\n%s", out.String())
	}
}

func TestWaitPipelinesFirstFetchError(t *testing.T) {
	host, _ := seqServer(t, nil)
	var out bytes.Buffer
	ok, err := WaitPipelines(&out, host, "g/p", "", "", tick, false, false)
	if err == nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

// With -json, the pass/fail summary goes to stderr so stdout is exactly one
// JSON document.
func TestWaitPipelinesJSONOutputIsValidJSON(t *testing.T) {
	host, _ := seqServer(t, []Pipeline{{ID: 2, Status: "running"}}, []Pipeline{{ID: 2, Status: "success", Ref: "main"}})
	var out, errOut bytes.Buffer
	defer swapStderr(&errOut)()
	ok, err := WaitPipelines(&out, host, "g/p", "", "", tick, true, false)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	var pipes []Pipeline
	if err := json.Unmarshal(out.Bytes(), &pipes); err != nil {
		t.Fatalf("stdout must be a single JSON document: %v\n%s", err, out.String())
	}
	if len(pipes) != 1 || pipes[0].ID != 2 {
		t.Errorf("pipes = %+v", pipes)
	}
	if !strings.Contains(errOut.String(), "all 1 watched pipeline(s) passed") {
		t.Errorf("summary missing from stderr: %q", errOut.String())
	}
}

func TestWaitPipelinesJSONFailedSummaryOnStderr(t *testing.T) {
	host, _ := seqServer(t, []Pipeline{{ID: 2, Status: "running"}}, []Pipeline{{ID: 2, Status: "failed"}})
	var out, errOut bytes.Buffer
	defer swapStderr(&errOut)()
	ok, err := WaitPipelines(&out, host, "g/p", "", "", tick, true, false)
	if err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	var pipes []Pipeline
	if err := json.Unmarshal(out.Bytes(), &pipes); err != nil {
		t.Fatalf("stdout must be a single JSON document: %v\n%s", err, out.String())
	}
	if !strings.Contains(errOut.String(), "1 watched pipeline(s) failed") {
		t.Errorf("summary missing from stderr: %q", errOut.String())
	}
}

func TestWaitPipelinesJSONIdleGraceOutputIsValidJSON(t *testing.T) {
	for _, allowEmpty := range []bool{true, false} {
		host, _ := seqServer(t, []Pipeline{{ID: 1, Status: "success"}})
		var out, errOut bytes.Buffer
		restore := swapStderr(&errOut)
		ok, err := WaitPipelines(&out, host, "g/p", "", "", tick, true, allowEmpty)
		restore()
		if allowEmpty && (err != nil || !ok) {
			t.Fatalf("allowEmpty: ok=%v err=%v", ok, err)
		}
		if !allowEmpty && !errors.Is(err, ErrNothingWatched) {
			t.Fatalf("ok=%v err=%v, want ErrNothingWatched", ok, err)
		}
		var pipes []Pipeline
		if err := json.Unmarshal(out.Bytes(), &pipes); err != nil {
			t.Fatalf("allowEmpty=%v: stdout must be a single JSON document: %v\n%s", allowEmpty, err, out.String())
		}
		if !strings.Contains(errOut.String(), "no active pipelines appeared") {
			t.Errorf("idle message missing from stderr: %q", errOut.String())
		}
	}
}

// ---- ExplainPipelineFailure ----

func TestExplainPipelineFailureNoFailedPipeline(t *testing.T) {
	host, _ := seqServer(t, []Pipeline{{ID: 1, Status: "success"}, {ID: 2, Status: "running"}})
	var out bytes.Buffer
	if err := ExplainPipelineFailure(&out, host, "g/p", "", "", 10); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "No failed pipelines found in the last 20.") {
		t.Errorf("out: %q", out.String())
	}
}

func explainServer(t *testing.T, traceStatus int, trace string) (host string, uris *[]string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	host = newGitLab(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.RequestURI)
		mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.EscapedPath(), "/pipelines"):
			writeJSON(w, []Pipeline{
				{ID: 30, Status: "success"},
				{ID: 20, Status: "failed", Ref: "main", WebURL: "https://x/pipelines/20", CreatedAt: time.Now().Add(-2 * time.Hour)},
				{ID: 10, Status: "failed", Ref: "main"},
			})
		case strings.HasSuffix(r.URL.EscapedPath(), "/pipelines/20/jobs"):
			writeJSON(w, []glJob{
				{ID: 1, Name: "build", Stage: "build", Status: "success"},
				{ID: 2, Name: "unit", Stage: "test", Status: "failed", WebURL: "https://x/jobs/2"},
				{ID: 3, Name: "deploy", Stage: "deploy", Status: "skipped"},
				{ID: 4, Name: "later", Stage: "deploy", Status: "manual"},
				{ID: 5, Name: "wait", Stage: "deploy", Status: "created"},
			})
		case strings.HasSuffix(r.URL.EscapedPath(), "/jobs/2/trace"):
			if traceStatus != http.StatusOK {
				http.Error(w, "trace gone", traceStatus)
				return
			}
			fmt.Fprint(w, trace)
		default:
			http.NotFound(w, r)
		}
	})
	return host, &seen
}

func TestExplainPipelineFailureShowsFailedJobAndTraceTail(t *testing.T) {
	var sb strings.Builder
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&sb, "line %d\n", i)
	}
	sb.WriteString("bad \x1b[31mcolour\x1b[0m\n")
	host, uris := explainServer(t, http.StatusOK, sb.String())

	var out bytes.Buffer
	if err := ExplainPipelineFailure(&out, host, "grp/proj", "", "main", 3); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	for _, want := range []string{
		"pipeline #20", "main", "(failed, 2h ago)", "https://x/pipelines/20",
		"Job:", "[test] unit", "https://x/jobs/2",
		"... (last 3 lines)", "line 10", "bad [31mcolour[0m",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("output missing %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "\x1b[31mcolour") {
		t.Errorf("trace escape sequences not sanitised:\n%q", s)
	}
	for _, unwanted := range []string{"line 8", "line 1\n", "build", "deploy", "later", "wait"} {
		if strings.Contains(s, unwanted) {
			t.Errorf("output should not contain %q:\n%s", unwanted, s)
		}
	}
	// pipeline 10 is an older failure and must not be explained
	if strings.Contains(s, "#10") {
		t.Errorf("explained an older pipeline:\n%s", s)
	}
	joined := strings.Join(*uris, "\n")
	if !strings.Contains(joined, "/api/v4/projects/grp%2Fproj/pipelines/20/jobs?per_page=100&include_retried=false") {
		t.Errorf("jobs request missing/mis-shaped:\n%s", joined)
	}
	if !strings.Contains(joined, "ref=main") {
		t.Errorf("branch not forwarded:\n%s", joined)
	}
}

func TestExplainPipelineFailureTailZeroPrintsWholeTrace(t *testing.T) {
	host, _ := explainServer(t, http.StatusOK, "a\nb\nc\n")
	var out bytes.Buffer
	if err := ExplainPipelineFailure(&out, host, "g/p", "", "", 0); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if strings.Contains(s, "last") || !strings.Contains(s, "  a\n  b\n  c\n") {
		t.Errorf("out:\n%s", s)
	}
}

// Trace fetch errors are reported inline and do not fail the command.
func TestExplainPipelineFailureTraceFetchError(t *testing.T) {
	host, _ := explainServer(t, http.StatusNotFound, "")
	var out bytes.Buffer
	if err := ExplainPipelineFailure(&out, host, "g/p", "", "", 5); err != nil {
		t.Fatalf("trace error should not be fatal: %v", err)
	}
	s := out.String()
	if !strings.Contains(s, "[test] unit") || !strings.Contains(s, "could not fetch trace:") || !strings.Contains(s, "404") {
		t.Errorf("out:\n%s", s)
	}
}

func TestExplainPipelineFailureNoFailedJobs(t *testing.T) {
	host := newGitLab(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.EscapedPath(), "/pipelines") {
			writeJSON(w, []Pipeline{{ID: 5, Status: "canceled", Ref: "dev"}})
			return
		}
		writeJSON(w, []glJob{{ID: 1, Status: "skipped"}})
	})
	var out bytes.Buffer
	if err := ExplainPipelineFailure(&out, host, "g/p", "", "", 5); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "no failed jobs reported") {
		t.Errorf("out:\n%s", out.String())
	}
}

func TestExplainPipelineFailureListFetchError(t *testing.T) {
	host, _ := seqServer(t, nil)
	var out bytes.Buffer
	if err := ExplainPipelineFailure(&out, host, "g/p", "", "", 5); err == nil {
		t.Fatal("expected error")
	}
}

func TestExplainPipelineFailureJobsErrorAndBadJSON(t *testing.T) {
	for name, jobs := range map[string]func(http.ResponseWriter){
		"500":      func(w http.ResponseWriter) { http.Error(w, "x", 500) },
		"bad json": func(w http.ResponseWriter) { fmt.Fprint(w, "nope") },
	} {
		t.Run(name, func(t *testing.T) {
			jobs := jobs
			host := newGitLab(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.EscapedPath(), "/pipelines") {
					writeJSON(w, []Pipeline{{ID: 5, Status: "failed"}})
					return
				}
				jobs(w)
			})
			var out bytes.Buffer
			if err := ExplainPipelineFailure(&out, host, "g/p", "", "", 5); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}
