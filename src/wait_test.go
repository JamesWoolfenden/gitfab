package gitfab

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// swapStderr redirects the package's stderr notice writer; call the result to restore.
func swapStderr(w io.Writer) func() {
	old := stderr
	stderr = w
	return func() { stderr = old }
}

// ghSeqServer serves the given workflow-run lists in order (repeating the
// last) and points ghAPIBase/ghClient at it.
func ghSeqServer(t *testing.T, resps ...[]WorkflowRun) *int32 {
	t.Helper()
	var n int32
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		i := int(atomic.AddInt32(&n, 1)) - 1
		if i >= len(resps) {
			i = len(resps) - 1
		}
		resp := resps[i]
		mu.Unlock()
		writeJSON(w, workflowRunsResponse{WorkflowRuns: resp})
	}))
	t.Cleanup(srv.Close)
	oldC, oldB := ghClient, ghAPIBase
	ghClient = &http.Client{Timeout: 10 * time.Second}
	ghAPIBase = srv.URL
	t.Cleanup(func() { ghClient, ghAPIBase = oldC, oldB })
	return &n
}

func TestWaitRunsNothingAppearsReturnsNothingWatched(t *testing.T) {
	old := WorkflowRun{ID: 1, Status: "completed", Conclusion: "success", CreatedAt: time.Now().Add(-time.Hour)}
	calls := ghSeqServer(t, []WorkflowRun{old})
	var out, errOut bytes.Buffer
	defer swapStderr(&errOut)()
	ok, err := WaitRuns(&out, "o", "r", "", "", tick, false, false)
	if ok || !errors.Is(err, ErrNothingWatched) {
		t.Fatalf("ok=%v err=%v, want false + ErrNothingWatched", ok, err)
	}
	if code, ferr := WaitExitCode(ok, err); code != ExitNothingWatched || ferr != nil {
		t.Errorf("exit code = %d (%v), want 2", code, ferr)
	}
	if got := atomic.LoadInt32(calls); got != 6 {
		t.Errorf("fetches = %d, want 6", got)
	}
	if !strings.Contains(errOut.String(), "exiting 2") {
		t.Errorf("stderr notice missing: %q", errOut.String())
	}
	if !strings.Contains(out.String(), "no active runs appeared") {
		t.Errorf("stdout message missing:\n%s", out.String())
	}
}

func TestWaitRunsAllowEmptyRestoresOldBehaviour(t *testing.T) {
	ghSeqServer(t, []WorkflowRun{{ID: 1, Status: "completed", Conclusion: "success", CreatedAt: time.Now().Add(-time.Hour)}})
	var out, errOut bytes.Buffer
	defer swapStderr(&errOut)()
	ok, err := WaitRuns(&out, "o", "r", "", "", tick, false, true)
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

// A run created after the wait started and first seen already completed is judged.
func TestWaitRunsJudgesRunCreatedAfterStartFirstSeenCompleted(t *testing.T) {
	for _, c := range []struct {
		conclusion string
		ok         bool
		code       int
	}{{"failure", false, ExitFailed}, {"success", true, ExitOK}} {
		t.Run(c.conclusion, func(t *testing.T) {
			old := WorkflowRun{ID: 1, Status: "completed", Conclusion: "failure", CreatedAt: time.Now().Add(-time.Hour)}
			fresh := WorkflowRun{ID: 2, Status: "completed", Conclusion: c.conclusion, CreatedAt: time.Now().Add(time.Minute)}
			ghSeqServer(t, []WorkflowRun{old}, []WorkflowRun{fresh, old})
			var out, errOut bytes.Buffer
			defer swapStderr(&errOut)()
			ok, err := WaitRuns(&out, "o", "r", "", "", tick, false, false)
			if err != nil || ok != c.ok {
				t.Fatalf("ok=%v err=%v, want ok=%v\n%s", ok, err, c.ok, out.String())
			}
			if code, _ := WaitExitCode(ok, err); code != c.code {
				t.Errorf("exit code = %d, want %d", code, c.code)
			}
		})
	}
}

// A finished run that predates the wait is ignored (documented behaviour), even
// when a new run is active alongside it.
func TestWaitRunsIgnoresFinishedRunCreatedBeforeStart(t *testing.T) {
	old := WorkflowRun{ID: 1, Status: "completed", Conclusion: "failure", CreatedAt: time.Now().Add(-time.Hour)}
	ghSeqServer(t,
		[]WorkflowRun{old, {ID: 2, Status: "in_progress", CreatedAt: time.Now()}},
		[]WorkflowRun{old, {ID: 2, Status: "completed", Conclusion: "success", CreatedAt: time.Now()}})
	var out, errOut bytes.Buffer
	defer swapStderr(&errOut)()
	ok, err := WaitRuns(&out, "o", "r", "", "", tick, false, false)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v (old failure must be ignored)\n%s", ok, err, out.String())
	}
	if !strings.Contains(out.String(), "all 1 watched run(s) passed") {
		t.Errorf("out:\n%s", out.String())
	}
}

// The mapping main.go applies to the wait result before os.Exit.
func TestWaitExitCode(t *testing.T) {
	boom := errors.New("boom")
	cases := []struct {
		name    string
		ok      bool
		err     error
		code    int
		wantErr bool
	}{
		{"passed", true, nil, 0, false},
		{"failed", false, nil, 1, false},
		{"nothing watched", false, ErrNothingWatched, 2, false},
		{"wrapped nothing watched", false, errors.Join(ErrNothingWatched), 2, false},
		{"fetch error", false, boom, 1, true},
		{"error with ok true", true, boom, 1, true},
	}
	for _, c := range cases {
		code, err := WaitExitCode(c.ok, c.err)
		if code != c.code || (err != nil) != c.wantErr {
			t.Errorf("%s: got (%d, %v), want (%d, err=%v)", c.name, code, err, c.code, c.wantErr)
		}
	}
}

// With -json, stdout must be exactly one JSON document in every outcome; the
// human summary lines go to stderr.
func TestWaitRunsJSONOutputIsValidJSON(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name       string
		resps      [][]WorkflowRun
		allowEmpty bool
		wantOK     bool
		wantErr    error
		wantStderr string
	}{
		{"passed", [][]WorkflowRun{{{ID: 5, Status: "in_progress", CreatedAt: now}}, {{ID: 5, Status: "completed", Conclusion: "success", CreatedAt: now}}}, false, true, nil, "all 1 watched run(s) passed"},
		{"failed", [][]WorkflowRun{{{ID: 5, Status: "in_progress", CreatedAt: now}}, {{ID: 5, Status: "completed", Conclusion: "failure", CreatedAt: now}}}, false, false, nil, "1 watched run(s) failed"},
		{"nothing watched", [][]WorkflowRun{{{ID: 1, Status: "completed", Conclusion: "success", CreatedAt: now.Add(-time.Hour)}}}, false, false, ErrNothingWatched, "no active runs appeared"},
		{"nothing watched allow-empty", [][]WorkflowRun{{{ID: 1, Status: "completed", Conclusion: "success", CreatedAt: now.Add(-time.Hour)}}}, true, true, nil, "no active runs appeared"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ghSeqServer(t, c.resps...)
			var out, errOut bytes.Buffer
			defer swapStderr(&errOut)()
			ok, err := WaitRuns(&out, "o", "r", "", "", tick, true, c.allowEmpty)
			if ok != c.wantOK || !errors.Is(err, c.wantErr) {
				t.Fatalf("ok=%v err=%v, want %v %v", ok, err, c.wantOK, c.wantErr)
			}
			var runs []WorkflowRun
			if err := json.Unmarshal(out.Bytes(), &runs); err != nil {
				t.Fatalf("stdout must be a single JSON document: %v\n%s", err, out.String())
			}
			if !strings.Contains(errOut.String(), c.wantStderr) {
				t.Errorf("stderr missing %q: %q", c.wantStderr, errOut.String())
			}
		})
	}
}
