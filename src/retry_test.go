package gitfab

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// step is one scripted server reply. code 0 means 200 with body; drop closes
// the connection without replying (a transport error); raw is sent verbatim;
// trunc is sent with a Content-Length larger than itself, so the body is cut short.
type step struct {
	code  int
	drop  bool
	raw   string
	trunc string
	reset string // sent with a too-large Content-Length, then the connection is reset (TCP RST)
	body  any
}

// resetMidBody hijacks the connection, sends the status line, headers (with a
// Content-Length larger than what follows) and part of the body, then aborts
// the connection with a TCP RST (SO_LINGER 0) instead of a clean FIN.
func resetMidBody(w http.ResponseWriter, partial string) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
		len(partial)+100, partial)
	// Let the client read the headers and the partial body before the reset.
	time.Sleep(100 * time.Millisecond)
	raw := net.Conn(conn)
	if tc, ok := raw.(*tls.Conn); ok {
		raw = tc.NetConn() // skip the TLS close_notify: reset the TCP socket itself
	}
	if tcp, ok := raw.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	_ = raw.Close()
}

func resetBody(w http.ResponseWriter, r *http.Request) { resetMidBody(w, `[{"id":1,"stat`) }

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
		case s.trunc != "":
			w.Header().Set("Content-Length", strconv.Itoa(len(s.trunc)+100))
			_, _ = io.WriteString(w, s.trunc)
		case s.reset != "":
			resetMidBody(w, s.reset)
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

// ---- classification of real network and body errors ----

// ghFetchErr runs the real fetchWorkflowRuns against h with client c.
func ghFetchErr(t *testing.T, h http.HandlerFunc, c *http.Client) error {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	oldC, oldB := ghClient, ghAPIBase
	ghClient, ghAPIBase = c, srv.URL
	defer func() { ghClient, ghAPIBase = oldC, oldB }()
	_, err := fetchWorkflowRuns(context.Background(), "o", "r", "", "")
	return err
}

// glFetchErr runs the real fetchPipelines against a trusted TLS server running h.
func glFetchErr(t *testing.T, h http.HandlerFunc, timeout time.Duration) error {
	t.Helper()
	host := newGitLab(t, h)
	glClient.Transport.(*http.Transport).DisableKeepAlives = true
	glClient.Timeout = timeout
	_, err := fetchPipelines(context.Background(), host, "g/p", "", "")
	return err
}

func truncatedBody(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Length", "1000")
	_, _ = io.WriteString(w, `[{"id":1,"stat`)
}

func stallingBody(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Length", "1000")
	_, _ = io.WriteString(w, `[{"id":1,"stat`)
	w.(http.Flusher).Flush()
	select {
	case <-r.Context().Done():
	case <-time.After(5 * time.Second):
	}
}

func emptyBody(w http.ResponseWriter, r *http.Request) {}

func invalidJSON(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "{not json") }

func TestIsTransientRealErrors(t *testing.T) {
	short := func() *http.Client {
		return &http.Client{Timeout: 150 * time.Millisecond, Transport: &http.Transport{DisableKeepAlives: true}}
	}
	plain := func() *http.Client {
		return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	}
	dns := func(d *net.DNSError) error {
		return &url.Error{Op: "Get", URL: "https://example.invalid/", Err: &net.OpError{Op: "dial", Net: "tcp", Err: d}}
	}

	// Untrusted certificate: a real TLS handshake against a server the client does not trust.
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(emptyBody))
	t.Cleanup(tlsSrv.Close)
	_, untrustedErr := (&http.Client{Timeout: 5 * time.Second}).Get(tlsSrv.URL)
	var ua x509.UnknownAuthorityError
	if !errors.As(untrustedErr, &ua) {
		t.Fatalf("setup: want x509.UnknownAuthorityError, got %T %v", untrustedErr, untrustedErr)
	}

	// Unsupported scheme: rejected by net/http before any lookup or dial.
	_, schemeErr := (&http.Client{}).Get("ftp://example.invalid/x")
	if schemeErr == nil {
		t.Fatal("setup: ftp scheme should be rejected")
	}

	// Connection refused: a listener that was open and then closed.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	_, refusedErr := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + addr + "/")
	if refusedErr == nil {
		t.Fatal("setup: expected connection refused")
	}

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"dns no such host", dns(&net.DNSError{Err: "no such host", Name: "example.invalid", IsNotFound: true}), false},
		{"dns temporary failure", dns(&net.DNSError{Err: "server misbehaving", Name: "example.invalid", IsTemporary: true}), true},
		{"dns timeout", dns(&net.DNSError{Err: "i/o timeout", Name: "example.invalid", IsTimeout: true}), true},
		{"tls unknown authority", untrustedErr, false},
		{"tls hostname", &url.Error{Op: "Get", URL: "x", Err: x509.HostnameError{Certificate: tlsSrv.Certificate(), Host: "h"}}, false},
		{"tls invalid cert", &url.Error{Op: "Get", URL: "x", Err: x509.CertificateInvalidError{Reason: x509.Expired}}, false},
		{"tls verification error", &url.Error{Op: "Get", URL: "x", Err: &tls.CertificateVerificationError{Err: errors.New("bad")}}, false},
		{"unsupported scheme", schemeErr, false},
		{"connection refused", refusedErr, true},
		{"gh truncated body", ghFetchErr(t, truncatedBody, plain()), true},
		{"gh body stalls past client timeout", ghFetchErr(t, stallingBody, short()), true},
		{"gh empty body", ghFetchErr(t, emptyBody, plain()), true},
		{"gh invalid json", ghFetchErr(t, invalidJSON, plain()), false},
		{"gl truncated body", glFetchErr(t, truncatedBody, 5*time.Second), true},
		{"gl body stalls past client timeout", glFetchErr(t, stallingBody, 150*time.Millisecond), true},
		{"gl empty body", glFetchErr(t, emptyBody, 5*time.Second), true},
		{"gl invalid json", glFetchErr(t, invalidJSON, 5*time.Second), false},
	}
	for _, c := range cases {
		if c.err == nil {
			t.Errorf("%s: setup produced no error", c.name)
			continue
		}
		if got := isTransient(c.err); got != c.want {
			t.Errorf("%s: isTransient = %v, want %v (err: %v)", c.name, got, c.want, c.err)
		}
	}
}

// The decode error text is unchanged by the classification fix.
func TestDecodeErrorTextUnchanged(t *testing.T) {
	err := ghFetchErr(t, invalidJSON, &http.Client{Timeout: 5 * time.Second})
	if err == nil || !strings.HasPrefix(err.Error(), "decode response: ") {
		t.Errorf("err = %v, want prefix %q", err, "decode response: ")
	}
}

// A connection reset (TCP RST) while the response body is being read is
// transient, and is still reported as a decode error. On Windows the reset may
// surface as "forcibly closed" (a net.Error) or as io.ErrUnexpectedEOF
// depending on timing; either way it must be transient.
func TestResetMidBodyIsTransient(t *testing.T) {
	plain := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	for _, c := range []struct {
		name, prefix string
		err          error
	}{
		{"gh", "decode response: ", ghFetchErr(t, resetBody, plain)},
		{"gl", "decode pipelines: ", glFetchErr(t, resetBody, 5*time.Second)},
	} {
		if c.err == nil {
			t.Errorf("%s: setup produced no error", c.name)
			continue
		}
		if !strings.HasPrefix(c.err.Error(), c.prefix) {
			t.Errorf("%s: err = %v, want prefix %q", c.name, c.err, c.prefix)
		}
		if !isTransient(c.err) {
			t.Errorf("%s: reset mid-body classified permanent: %v", c.name, c.err)
		}
		t.Logf("%s: %v (unexpectedEOF=%v)", c.name, c.err, errors.Is(c.err, io.ErrUnexpectedEOF))
	}
}

// One reset mid-body is retried like any other transient error.
func TestLoopsRecoverFromResetMidBody(t *testing.T) {
	forEachLoop(t, func(t *testing.T, l loop) {
		calls := l.script(t, l.active, step{reset: `[{"id":1,"stat`}, l.done)
		var out, errOut bytes.Buffer
		defer swapStderr(&errOut)()
		ok, err := l.run(&out)
		if err != nil || !ok {
			t.Fatalf("ok=%v err=%v, want recovery", ok, err)
		}
		if got := atomic.LoadInt32(calls); got != 3 {
			t.Errorf("fetches = %d, want 3", got)
		}
		if got := retryLines(errOut.String()); got != 1 {
			t.Errorf("retry notices = %d, want exactly 1: %q", got, errOut.String())
		}
	})
}

// One truncated body mid-wait is retried like any other transient error.
func TestLoopsRecoverFromTruncatedBody(t *testing.T) {
	forEachLoop(t, func(t *testing.T, l loop) {
		calls := l.script(t, l.active, step{trunc: `[{"id":1,"stat`}, l.done)
		var out, errOut bytes.Buffer
		defer swapStderr(&errOut)()
		ok, err := l.run(&out)
		if err != nil || !ok {
			t.Fatalf("ok=%v err=%v, want recovery", ok, err)
		}
		if got := atomic.LoadInt32(calls); got != 3 {
			t.Errorf("fetches = %d, want 3", got)
		}
		if got := retryLines(errOut.String()); got != 1 {
			t.Errorf("retry notices = %d, want exactly 1: %q", got, errOut.String())
		}
	})
}

// A server certificate the client does not trust is permanent: abort at once,
// one connection attempt, no retry notice, no request reaching the handler.
func TestLoopsUntrustedCertificateAbortsImmediately(t *testing.T) {
	forEachLoop(t, func(t *testing.T, l loop) {
		calls := l.script(t, l.active, l.done)
		var dials int32
		tr := &http.Transport{
			DisableKeepAlives: true, // default root pool: does not trust httptest's cert
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				atomic.AddInt32(&dials, 1)
				return (&net.Dialer{}).DialContext(ctx, network, addr)
			},
		}
		oldG, oldL, oldB := ghClient, glClient, ghAPIBase
		// GitHub scripts run over plain HTTP; point it at a TLS server so the handshake is what fails.
		var ghReqs int32
		ghTLS := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { atomic.AddInt32(&ghReqs, 1) }))
		defer ghTLS.Close()
		ghAPIBase = ghTLS.URL
		ghClient = &http.Client{Timeout: 10 * time.Second, Transport: tr}
		glClient = &http.Client{Timeout: 10 * time.Second, Transport: tr, CheckRedirect: oldL.CheckRedirect}
		defer func() { ghClient, glClient, ghAPIBase = oldG, oldL, oldB }()

		var out, errOut bytes.Buffer
		defer swapStderr(&errOut)()
		ok, err := l.run(&out)
		if err == nil || ok {
			t.Fatalf("ok=%v err=%v, want an error", ok, err)
		}
		if got := atomic.LoadInt32(&dials); got != 1 {
			t.Errorf("connection attempts = %d, want 1 (no retry)", got)
		}
		if got := atomic.LoadInt32(calls) + atomic.LoadInt32(&ghReqs); got != 0 {
			t.Errorf("requests reaching the server = %d, want 0", got)
		}
		if errOut.Len() != 0 {
			t.Errorf("no retry notice expected, got %q", errOut.String())
		}
	})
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
