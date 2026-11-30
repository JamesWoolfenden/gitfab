package gitfab

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// step is one scripted server reply. code 0 means 200 with body; drop closes
// the connection without replying (a transport error); raw is sent verbatim.
type step struct {
	code int
	drop bool
	raw  string
	body any
}

func scriptHandler(n *int32, steps []step) http.HandlerFunc {
	var mu sync.Mutex
	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		i := int(atomic.AddInt32(n, 1)) - 1
		if i >= len(steps) {
			i = len(steps) - 1
		}
		s := steps[i]
		mu.Unlock()
		switch {
		case s.drop:
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
		case s.raw != "":
			_, _ = io.WriteString(w, s.raw)
		case s.code != 0:
			http.Error(w, fmt.Sprintf("scripted %d", s.code), s.code)
		default:
			writeJSON(w, s.body)
		}
	}
}

func ghScript(t *testing.T, steps ...step) *int32 {
	t.Helper()
	var n int32
	srv := httptest.NewServer(scriptHandler(&n, steps))
	t.Cleanup(srv.Close)
	oldC, oldB := ghClient, ghAPIBase
	ghClient = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	ghAPIBase = srv.URL
	t.Cleanup(func() { ghClient, ghAPIBase = oldC, oldB })
	return &n
}

func glScript(t *testing.T, steps ...step) (host string, n *int32) {
	t.Helper()
	n = new(int32)
	host = newGitLab(t, scriptHandler(n, steps))
	// No keep-alive, so a dropped connection is not silently retried by net/http.
	glClient.Transport.(*http.Transport).DisableKeepAlives = true
	return host, n
}

func ghRuns(r ...WorkflowRun) step { return step{body: workflowRunsResponse{WorkflowRuns: r}} }
func glPipes(p ...Pipeline) step   { return step{body: p} }
func code(c int) step              { return step{code: c} }

var (
	ghActive = ghRuns(WorkflowRun{ID: 1, Status: "in_progress"})
	ghDone   = ghRuns(WorkflowRun{ID: 1, Status: "completed", Conclusion: "success"})
	glActive = glPipes(Pipeline{ID: 1, Status: "running"})
	glDone   = glPipes(Pipeline{ID: 1, Status: "success"})
)

// loop adapts the four polling loops to one signature so the same scenarios
// run against each. active/done are the scripted "still running" and
// "finished and passed" replies for that provider.
type loop struct {
	name         string
	script       func(t *testing.T, steps ...step) *int32
	active, done step
	run          func(out io.Writer) (ok bool, err error)
}

func loops(t *testing.T) []loop {
	t.Helper()
	var host string
	return []loop{
		{
			name:   "WaitRuns",
			script: ghScript, active: ghActive, done: ghDone,
			run: func(out io.Writer) (bool, error) {
				return WaitRuns(out, "o", "r", "", "", tick, false, false)
			},
		},
		{
			name: "WaitPipelines",
			script: func(t *testing.T, steps ...step) *int32 {
				var n *int32
				host, n = glScript(t, steps...)
				return n
			},
			active: glActive, done: glDone,
			run: func(out io.Writer) (bool, error) {
				return WaitPipelines(out, host, "g/p", "", "", tick, false, false)
			},
		},
		{
			name:   "WatchRuns",
			script: ghScript, active: ghActive, done: ghDone,
			run: func(out io.Writer) (bool, error) {
				err := WatchRuns(out, "o", "r", "", "", tick)
				return err == nil, err
			},
		},
		{
			name: "WatchPipelines",
			script: func(t *testing.T, steps ...step) *int32 {
				var n *int32
				host, n = glScript(t, steps...)
				return n
			},
			active: glActive, done: glDone,
			run: func(out io.Writer) (bool, error) {
				err := WatchPipelines(out, host, "g/p", "", "", tick)
				return err == nil, err
			},
		},
	}
}

func forEachLoop(t *testing.T, f func(t *testing.T, l loop)) {
	for _, l := range loops(t) {
		l := l
		t.Run(l.name, func(t *testing.T) { f(t, l) })
	}
}

func retryLines(s string) int { return strings.Count(s, "transient error") }

// A single mid-wait 5xx, 429 or dropped connection is retried on the next
// tick and the loop finishes normally.
func TestLoopsRecoverFromOneTransientError(t *testing.T) {
	cases := map[string]step{
		"502":  code(502),
		"429":  code(429),
		"drop": {drop: true},
	}
	for name, bad := range cases {
		bad := bad
		t.Run(name, func(t *testing.T) {
			forEachLoop(t, func(t *testing.T, l loop) {
				calls := l.script(t, l.active, bad, l.done)
				var out, errOut bytes.Buffer
				defer swapStderr(&errOut)()
				ok, err := l.run(&out)
				if err != nil || !ok {
					t.Fatalf("ok=%v err=%v, want recovery", ok, err)
				}
				if got := atomic.LoadInt32(calls); got != 3 {
					t.Errorf("fetches = %d, want 3", got)
				}
				if !strings.Contains(errOut.String(), "gitfab: transient error (attempt 2/3)") || !strings.Contains(errOut.String(), "retrying") {
					t.Errorf("retry notice missing from stderr: %q", errOut.String())
				}
				if strings.Contains(out.String(), "transient") {
					t.Errorf("retry notice leaked to stdout: %q", out.String())
				}
			})
		})
	}
}

// Three consecutive transient failures give up with the last error and exit 1.
func TestLoopsGiveUpAfterThreeConsecutiveTransientErrors(t *testing.T) {
	forEachLoop(t, func(t *testing.T, l loop) {
		calls := l.script(t, l.active, code(502), code(503), code(504), l.done)
		var out, errOut bytes.Buffer
		defer swapStderr(&errOut)()
		ok, err := l.run(&out)
		if err == nil || ok {
			t.Fatalf("ok=%v err=%v, want an error", ok, err)
		}
		if !strings.Contains(err.Error(), "504") {
			t.Errorf("err = %v, want the LAST error (504)", err)
		}
		if got := atomic.LoadInt32(calls); got != 4 {
			t.Errorf("fetches = %d, want 4 (1 ok + 3 failures, no 5th)", got)
		}
		if got := retryLines(errOut.String()); got != 2 {
			t.Errorf("retry lines = %d, want 2: %q", got, errOut.String())
		}
		if code, ferr := WaitExitCode(ok, err); code != ExitFailed || ferr == nil {
			t.Errorf("WaitExitCode = %d, %v; want 1 and the error", code, ferr)
		}
	})
}

// Every request failing from the very first one is also bounded.
func TestLoopsFirstFetchesAllTransientGiveUp(t *testing.T) {
	forEachLoop(t, func(t *testing.T, l loop) {
		calls := l.script(t, step{drop: true})
		var out, errOut bytes.Buffer
		defer swapStderr(&errOut)()
		ok, err := l.run(&out)
		if err == nil || ok {
			t.Fatalf("ok=%v err=%v, want an error", ok, err)
		}
		if got := atomic.LoadInt32(calls); got != 3 {
			t.Errorf("fetches = %d, want 3", got)
		}
	})
}

// A successful fetch resets the counter: fail, ok, fail, ok, fail must not give up.
func TestLoopsSuccessResetsConsecutiveFailureCount(t *testing.T) {
	forEachLoop(t, func(t *testing.T, l loop) {
		calls := l.script(t, l.active, code(502), code(502), l.active, code(502), code(502), l.active, code(502), l.done)
		var out, errOut bytes.Buffer
		defer swapStderr(&errOut)()
		ok, err := l.run(&out)
		if err != nil || !ok {
			t.Fatalf("ok=%v err=%v, want success (never 3 in a row)", ok, err)
		}
		if got := atomic.LoadInt32(calls); got != 9 {
			t.Errorf("fetches = %d, want 9", got)
		}
		if got := retryLines(errOut.String()); got != 5 {
			t.Errorf("retry lines = %d, want 5", got)
		}
	})
}

// Permanent errors abort at once with no retry and no retry notice.
func TestLoopsPermanentErrorsAbortImmediately(t *testing.T) {
	cases := map[string]step{
		"400":     code(400),
		"401":     code(401),
		"403":     code(403),
		"404":     code(404),
		"badjson": {raw: "{not json"},
	}
	for name, bad := range cases {
		bad := bad
		t.Run(name, func(t *testing.T) {
			forEachLoop(t, func(t *testing.T, l loop) {
				calls := l.script(t, l.active, bad, l.done)
				var out, errOut bytes.Buffer
				defer swapStderr(&errOut)()
				ok, err := l.run(&out)
				if err == nil || ok {
					t.Fatalf("ok=%v err=%v, want an error", ok, err)
				}
				if got := atomic.LoadInt32(calls); got != 2 {
					t.Errorf("fetches = %d, want 2 (no retry)", got)
				}
				if errOut.Len() != 0 {
					t.Errorf("no retry notice expected, got %q", errOut.String())
				}
			})
		})
	}
}

// A 404 on the very first fetch (typo'd repo or token) fails fast.
func TestLoopsFirstFetch401FailsFast(t *testing.T) {
	forEachLoop(t, func(t *testing.T, l loop) {
		calls := l.script(t, code(401))
		var out, errOut bytes.Buffer
		defer swapStderr(&errOut)()
		_, err := l.run(&out)
		if err == nil || !strings.Contains(err.Error(), "401") {
			t.Fatalf("err = %v", err)
		}
		if got := atomic.LoadInt32(calls); got != 1 {
			t.Errorf("fetches = %d, want 1", got)
		}
	})
}

// With -json the retry notice stays off stdout (the JSON document).
func TestWaitRunsRetryNoticeNotInJSONOutput(t *testing.T) {
	ghScript(t, ghActive, code(502), ghDone)
	var out, errOut bytes.Buffer
	defer swapStderr(&errOut)()
	ok, err := WaitRuns(&out, "o", "r", "", "", tick, true, false)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if strings.Contains(out.String(), "transient") || !strings.HasPrefix(strings.TrimSpace(out.String()), "[") {
		t.Errorf("stdout not pure JSON: %q", out.String())
	}
}

func TestIsTransient(t *testing.T) {
	for _, c := range []int{429, 500, 502, 503, 504} {
		if !isTransient(&httpStatusError{StatusCode: c}) {
			t.Errorf("%d should be transient", c)
		}
	}
	for _, c := range []int{400, 401, 403, 404, 422} {
		if isTransient(&httpStatusError{StatusCode: c}) {
			t.Errorf("%d should be permanent", c)
		}
	}
	wrapped := fmt.Errorf("outer: %w", &httpStatusError{StatusCode: 503})
	if !isTransient(wrapped) {
		t.Error("wrapped 503 should be transient")
	}
	if !isTransient(&url.Error{Op: "Get", URL: "x", Err: &net.OpError{Op: "dial", Err: errors.New("refused")}}) {
		t.Error("network error should be transient")
	}
	if isTransient(nil) || isTransient(context.Canceled) || isTransient(errors.New("decode response: bad")) {
		t.Error("nil, cancellation and plain errors are permanent")
	}
}

func TestTransientRetryCounter(t *testing.T) {
	var errOut bytes.Buffer
	defer swapStderr(&errOut)()
	var r transientRetry
	e := &httpStatusError{StatusCode: 502, msg: "bad gateway"}
	if !r.retry(e) || !r.retry(e) || r.retry(e) {
		t.Error("want retry, retry, give up")
	}
	r.ok()
	if !r.retry(e) {
		t.Error("counter should reset after ok")
	}
	if r.retry(&httpStatusError{StatusCode: 404}) {
		t.Error("404 must not retry")
	}
}
