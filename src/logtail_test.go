package gitfab

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// These tests pin the -fail log tail: the last N lines of the WHOLE log are
// shown (not of the first 4 MiB), through the real printJobLogTail (GitHub) and
// printGLJobTrace (GitLab) and through ExplainFailure / ExplainPipelineFailure.

// hostRewrite sends every request to the test server, so code that hard-codes
// https://api.github.com talks to httptest instead.
type hostRewrite struct{ target *url.URL }

func (h hostRewrite) RoundTrip(r *http.Request) (*http.Response, error) {
	r2 := r.Clone(r.Context())
	r2.URL.Scheme, r2.URL.Host = h.target.Scheme, h.target.Host
	return http.DefaultTransport.RoundTrip(r2)
}

// withGitHub points ghClient at a server running h.
func withGitHub(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	old := ghClient
	ghClient = &http.Client{Timeout: 30 * time.Second, Transport: hostRewrite{u}}
	t.Cleanup(func() { ghClient = old })
}

// logSink runs one real log printer against a server whose log body is written
// by body.
type logSink struct {
	name string
	run  func(t *testing.T, body http.HandlerFunc, tail int) (string, error)
}

var logSinks = []logSink{
	{"github", func(t *testing.T, body http.HandlerFunc, tail int) (string, error) {
		withGitHub(t, body)
		var out bytes.Buffer
		err := printJobLogTail(context.Background(), &out, "o", "r", "", 9, tail)
		return out.String(), err
	}},
	{"gitlab", func(t *testing.T, body http.HandlerFunc, tail int) (string, error) {
		host := newGitLab(t, body)
		var out bytes.Buffer
		err := printGLJobTrace(context.Background(), &out, host, "g/p", "", 9, tail)
		return out.String(), err
	}},
}

func forEachSink(t *testing.T, f func(t *testing.T, s logSink)) {
	for _, s := range logSinks {
		t.Run(s.name, func(t *testing.T) { f(t, s) })
	}
}

func serveString(s string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, s) }
}

// serveNumbered streams n lines. Line i is fmt.Sprintf(format, i); nothing is
// held in memory, so the body can be far larger than the test's own footprint.
func serveNumbered(n int, format string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		bw := bufio.NewWriterSize(w, 64<<10)
		for i := 1; i <= n; i++ {
			fmt.Fprintf(bw, format, i)
		}
		bw.Flush()
	}
}

// shown splits printer output into the log lines (indent removed) and whether
// the "... (last N lines)" marker was printed.
func shown(out string) (lines []string, marker bool) {
	for _, l := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		if strings.Contains(l, "... (last ") {
			marker = true
			continue
		}
		lines = append(lines, strings.TrimPrefix(l, "  "))
	}
	return lines, marker
}

// wantRange is "line from" .. "line to" inclusive.
func wantRange(from, to int) []string {
	var w []string
	for i := from; i <= to; i++ {
		w = append(w, fmt.Sprintf("line %d", i))
	}
	return w
}

func sameLines(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("shown %d lines, want %d\nfirst got %q, first want %q\nlast got %q, last want %q",
			len(got), len(want), first(got), first(want), last(got), last(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("line %d = %q, want %q (first got %q, last got %q)", i, got[i], want[i], first(got), last(got))
		}
	}
}

func first(s []string) string {
	if len(s) == 0 {
		return "<none>"
	}
	return s[0]
}
func last(s []string) string {
	if len(s) == 0 {
		return "<none>"
	}
	return s[len(s)-1]
}

// A log of ~18 MiB, far over the 4 MiB cap: the tail must be the real end.
const hugeLines = 1_500_000

func TestLogTailHugeLogShowsRealEnd(t *testing.T) {
	forEachSink(t, func(t *testing.T, s logSink) {
		out, err := s.run(t, serveNumbered(hugeLines, "line %d\n"), 5)
		if err != nil {
			t.Fatal(err)
		}
		got, marker := shown(out)
		sameLines(t, got, wantRange(hugeLines-4, hugeLines))
		if !marker || !strings.Contains(out, "... (last 5 lines)") {
			t.Errorf("marker missing: %q", out)
		}
	})
}

func TestExplainFailureHugeLogShowsRealEnd(t *testing.T) {
	withGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/actions/runs"):
			writeJSON(w, workflowRunsResponse{WorkflowRuns: []WorkflowRun{
				{ID: 7, Name: "ci", Status: "completed", Conclusion: "failure", HeadBranch: "main", CreatedAt: time.Now().Add(-time.Hour)}}})
		case strings.HasSuffix(p, "/runs/7/jobs"):
			writeJSON(w, jobsResponse{Jobs: []job{{ID: 9, Name: "unit", Conclusion: "failure", HTMLURL: "https://x/j"}}})
		case strings.HasSuffix(p, "/jobs/9/logs"):
			serveNumbered(hugeLines, "2024-05-01T10:00:00.0000000Z line %d\n")(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	var out bytes.Buffer
	if err := ExplainFailure(&out, "o", "r", "", "", 4); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range strings.Split(out.String(), "\n") {
		if strings.HasPrefix(l, "  line ") {
			got = append(got, strings.TrimPrefix(l, "  "))
		}
	}
	sameLines(t, got, wantRange(hugeLines-3, hugeLines)) // timestamps stripped too
	if !strings.Contains(out.String(), "... (last 4 lines)") {
		t.Errorf("marker missing:\n%.300s", out.String())
	}
}

func TestExplainPipelineFailureHugeTraceShowsRealEnd(t *testing.T) {
	host := newGitLab(t, func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.EscapedPath()
		switch {
		case strings.HasSuffix(p, "/pipelines"):
			writeJSON(w, []Pipeline{{ID: 20, Status: "failed", Ref: "main", CreatedAt: time.Now().Add(-time.Hour)}})
		case strings.HasSuffix(p, "/pipelines/20/jobs"):
			writeJSON(w, []glJob{{ID: 2, Name: "unit", Stage: "test", Status: "failed"}})
		case strings.HasSuffix(p, "/jobs/2/trace"):
			serveNumbered(hugeLines, "line %d\n")(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	var out bytes.Buffer
	if err := ExplainPipelineFailure(&out, host, "g/p", "", "", 4); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range strings.Split(out.String(), "\n") {
		if strings.HasPrefix(l, "  line ") {
			got = append(got, strings.TrimPrefix(l, "  "))
		}
	}
	sameLines(t, got, wantRange(hugeLines-3, hugeLines))
	if !strings.Contains(out.String(), "... (last 4 lines)") {
		t.Errorf("marker missing:\n%.300s", out.String())
	}
}

// Lines are exactly 64 bytes, so 65536 of them are exactly the 4 MiB cap.
const capLineFmt = "line %-58d\n" // "line " + 58-wide number + "\n" = 64 bytes

func capLine(i int) string { return strings.TrimRight(fmt.Sprintf(capLineFmt, i), "\n") }

func TestLogTailAroundTheCap(t *testing.T) {
	if got := len(fmt.Sprintf(capLineFmt, 1)); got != 64 {
		t.Fatalf("test line is %d bytes, want 64", got)
	}
	const cap = 4 << 20 / 64 // lines that fit in the cap
	for _, n := range []int{cap - 1, cap, cap + 1, cap + 5000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			forEachSink(t, func(t *testing.T, s logSink) {
				// tail > 0: always the true end of the whole log.
				out, err := s.run(t, serveNumbered(n, capLineFmt), 3)
				if err != nil {
					t.Fatal(err)
				}
				got, marker := shown(out)
				sameLines(t, got, []string{capLine(n - 2), capLine(n - 1), capLine(n)})
				if !marker {
					t.Error("marker missing")
				}

				// tail <= 0: unchanged, the whole log up to the 4 MiB cap.
				out, err = s.run(t, serveNumbered(n, capLineFmt), 0)
				if err != nil {
					t.Fatal(err)
				}
				got, marker = shown(out)
				wantN := min(n, cap)
				if marker || len(got) != wantN || got[0] != capLine(1) || got[wantN-1] != capLine(wantN) {
					t.Errorf("tail 0: %d lines (want %d), first %q, last %q, marker %v", len(got), wantN, first(got), last(got), marker)
				}
			})
		})
	}
}

func TestLogTailEdgeCases(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		tail   int
		want   []string
		marker bool
	}{
		{"empty log", "", 3, nil, false},
		{"only newlines", "\n\n\n", 3, nil, false},
		{"shorter than tail", "line 1\nline 2\n", 5, wantRange(1, 2), false},
		{"tail equals count", "line 1\nline 2\nline 3\n", 3, wantRange(1, 3), false},
		{"count is tail plus one", "line 1\nline 2\nline 3\nline 4\n", 3, wantRange(2, 4), true},
		{"tail one", "line 1\nline 2\nline 3\n", 1, wantRange(3, 3), true},
		{"no trailing newline", "line 1\nline 2\nline 3\nline 4", 3, wantRange(2, 4), true},
		{"no trailing newline short", "line 1\nline 2", 5, wantRange(1, 2), false},
		{"single line no newline", "line 1", 3, wantRange(1, 1), false},
		{"CRLF", "line 1\r\nline 2\r\nline 3\r\nline 4\r\n", 3, wantRange(2, 4), true},
		{"CRLF trailing blank lines", "line 1\r\nline 2\r\n\r\n\r\n", 2, wantRange(1, 2), false},
		{"CRLF no final newline", "line 1\r\nline 2\r\nline 3", 2, wantRange(2, 3), true},
		{"trailing blank lines ignored", "line 1\nline 2\nline 3\n\n\n\n", 2, wantRange(2, 3), true},
		{"trailing blank lines not counted", "line 1\nline 2\n\n\n", 2, wantRange(1, 2), false},
		{"interior blank line kept", "line 1\n\nline 3\n", 3, []string{"line 1", "", "line 3"}, false},
		{"interior blank lines count", "line 1\n\n\nline 4\n", 3, []string{"", "", "line 4"}, true},
		{"long blank run then line", "line 1\n\n\n\n\n\n\nline 2\n", 3, []string{"", "", "line 2"}, true},
		{"huge tail", "line 1\nline 2\n", 1 << 40, wantRange(1, 2), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			forEachSink(t, func(t *testing.T, s logSink) {
				out, err := s.run(t, serveString(c.body), c.tail)
				if err != nil {
					t.Fatal(err)
				}
				if len(c.want) == 0 {
					if out != "" {
						t.Fatalf("want no output, got %q", out)
					}
					return
				}
				got, marker := shown(out)
				sameLines(t, got, c.want)
				if marker != c.marker {
					t.Errorf("marker = %v, want %v\n%q", marker, c.marker, out)
				}
				if marker && !strings.Contains(out, fmt.Sprintf("(last %d lines)", c.tail)) {
					t.Errorf("marker should name %d lines: %q", c.tail, out)
				}
			})
		})
	}
}

// The marker is printed only when lines were dropped, in particular not when
// the log is exactly tail lines long.
func TestLogTailMarkerOnlyWhenDropped(t *testing.T) {
	forEachSink(t, func(t *testing.T, s logSink) {
		for n := 1; n <= 6; n++ {
			out, err := s.run(t, serveNumbered(n, "line %d\n"), 3)
			if err != nil {
				t.Fatal(err)
			}
			_, marker := shown(out)
			if want := n > 3; marker != want {
				t.Errorf("%d lines, tail 3: marker = %v, want %v", n, marker, want)
			}
		}
	})
}

func TestLogTailTailZeroIsWholeLog(t *testing.T) {
	forEachSink(t, func(t *testing.T, s logSink) {
		out, err := s.run(t, serveString("a\r\nb\n\nc\n\n"), 0)
		if err != nil {
			t.Fatal(err)
		}
		if out != "  a\n  b\n  \n  c\n" { // CR removed by sanitizing, trailing newlines trimmed
			t.Errorf("out = %q", out)
		}
	})
}

func TestLogTailLongSingleLine(t *testing.T) {
	forEachSink(t, func(t *testing.T, s logSink) {
		for _, size := range []int{testLineCap - 1, testLineCap, testLineCap + 1, 200 << 10, 5 << 20} {
			t.Run(fmt.Sprint(size), func(t *testing.T) {
				long := strings.Repeat("x", size)
				body := "before\n" + long + "\nafter"
				out, err := s.run(t, serveString(body), 3)
				if err != nil {
					t.Fatal(err)
				}
				got, marker := shown(out)
				if marker || len(got) != 3 || got[0] != "before" || got[2] != "after" {
					t.Fatalf("lines = %d (%q ... %q), marker %v", len(got), first(got), last(got), marker)
				}
				if size <= testLineCap {
					if got[1] != long {
						t.Errorf("line within the cap was altered (len %d)", len(got[1]))
					}
					return
				}
				if want := strings.Repeat("x", testLineCap) + testTruncMarker; got[1] != want {
					t.Errorf("long line len %d, want %d ending %q", len(got[1]), len(want), testTruncMarker)
				}
			})
		}
		// Many over-long lines: memory stays bounded and the end is still right.
		huge := strings.Repeat("y", 300<<10)
		out, err := s.run(t, func(w http.ResponseWriter, r *http.Request) {
			for i := 1; i <= 40; i++ {
				fmt.Fprintf(w, "%s\nline %d\n", huge, i)
			}
		}, 2)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := shown(out)
		sameLines(t, got, []string{strings.Repeat("y", testLineCap) + testTruncMarker, "line 40"})
	})
}

func TestLogTailSanitizesAndStripsTimestamps(t *testing.T) {
	body := "2024-05-01T10:00:00.0000000Z old \x1b[31mred\x1b[0m\n" +
		"2024-05-01T10:00:01.0000000Z mid \x1b]0;title\x07x\n" +
		"2024-05-01T10:00:02.0000000Z last \x1b[2Jend\n"
	for _, tail := range []int{2, 0} {
		t.Run(fmt.Sprint("tail", tail), func(t *testing.T) {
			// github: ESC and BEL removed, timestamp stripped.
			out, err := logSinks[0].run(t, serveString(body), tail)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := shown(out)
			want := []string{"mid ]0;titlex", "last [2Jend"}
			if tail == 0 {
				want = append([]string{"old [31mred[0m"}, want...)
			}
			sameLines(t, got, want)

			// gitlab: only sanitised, the timestamp text is left alone.
			out, err = logSinks[1].run(t, serveString(body), tail)
			if err != nil {
				t.Fatal(err)
			}
			got, _ = shown(out)
			if strings.ContainsAny(strings.Join(got, "\n"), "\x1b\x07") {
				t.Errorf("control characters survived: %q", out)
			}
			if got[len(got)-1] != "2024-05-01T10:00:02.0000000Z last [2Jend" {
				t.Errorf("last gitlab line = %q", got[len(got)-1])
			}
		})
	}
}

// A body that dies mid-stream is reported as an error, and nothing is printed.
func TestLogTailReadErrorIsReturned(t *testing.T) {
	broken := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100000")
		io.WriteString(w, "line 1\nline 2\n")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	for _, tail := range []int{3, 0} {
		forEachSink(t, func(t *testing.T, s logSink) {
			out, err := s.run(t, broken, tail)
			if err == nil {
				t.Fatalf("tail %d: want a read error, got none (out %q)", tail, out)
			}
			if out != "" {
				t.Errorf("tail %d: printed %q despite the error", tail, out)
			}
		})
	}
}

// printLogTail itself: a reader that errors after some data.
func TestPrintLogTailReaderError(t *testing.T) {
	r := io.MultiReader(strings.NewReader("a\nb\n"), errReader{})
	var out bytes.Buffer
	if err := printLogTail(&out, r, 2, sanitizeLog); err == nil || out.Len() != 0 {
		t.Errorf("err = %v, out = %q", err, out.String())
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// Independent of the production constants, so changing them fails the tests.
const (
	testLineCap     = 64 << 10
	testTruncMarker = " ...[line truncated]"
)
