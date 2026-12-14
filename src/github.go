package gitfab

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"text/tabwriter"
	"time"
)

const (
	colReset  = "\033[0m"
	colYellow = "\033[33m"
	colGreen  = "\033[32m"
	colRed    = "\033[31m"
	colDim    = "\033[90m"
	clearScr  = "\033[H\033[J"
)

// ParseOwnerRepo extracts the <owner>/<repo> pair from a git remote URL.
func ParseOwnerRepo(remoteURL string) (owner, repo string, err error) {
	httpsURL := TranslateGit2Url(remoteURL)
	u, err := url.Parse(httpsURL)
	if err != nil {
		return "", "", fmt.Errorf("parse remote url: %w", err)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 {
		return "", "", fmt.Errorf("could not determine owner/repo from %q", remoteURL)
	}
	return parts[0], parts[1], nil
}

// httpTimeout bounds each API request (including reading the body) so a
// stalled connection cannot hang -wait/-watch or a CI gate forever.
const httpTimeout = 60 * time.Second

// ghClient is the HTTP client for GitHub API calls.
var ghClient = &http.Client{Timeout: httpTimeout}

// ghAPIBase is the GitHub API root; a variable so tests can point it at httptest.
var ghAPIBase = "https://api.github.com"

func ghGet(ctx context.Context, endpoint, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "gitfab")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := ghClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, &httpStatusError{StatusCode: resp.StatusCode, msg: fmt.Sprintf("github api %s %s: %s", endpoint, resp.Status, strings.TrimSpace(string(body)))}
	}
	return resp, nil
}

// httpStatusError is a non-2xx API response. Its message is the plain text of
// the failure; StatusCode lets the wait/watch loops tell transient from permanent.
type httpStatusError struct {
	StatusCode int
	msg        string
}

func (e *httpStatusError) Error() string { return e.msg }

// maxTransientFailures is how many consecutive transient fetch errors the
// wait/watch loops tolerate before giving up with the last error.
const maxTransientFailures = 3

// isTransient reports whether a fetch error is worth retrying: a network or
// timeout error (including one while reading the body: truncated, empty or
// stalled), HTTP 5xx, or HTTP 429. Permanent errors (400/401/403/404, bad JSON,
// a cancelled context, an unknown host, a bad certificate, an unsupported URL
// scheme) are not.
func isTransient(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var se *httpStatusError
	if errors.As(err, &se) {
		return se.StatusCode >= 500 || se.StatusCode == http.StatusTooManyRequests
	}
	var (
		dns  *net.DNSError
		ua   x509.UnknownAuthorityError
		ci   x509.CertificateInvalidError
		he   x509.HostnameError
		cve  *tls.CertificateVerificationError
		ne   net.Error
		ue   *url.Error
		perm = errors.As(err, &ua) || errors.As(err, &ci) || errors.As(err, &he) || errors.As(err, &cve) ||
			(errors.As(err, &dns) && dns.IsNotFound) ||
			// net/http gives this error no type, so match its text.
			(errors.As(err, &ue) && strings.Contains(ue.Err.Error(), "unsupported protocol scheme"))
	)
	if perm {
		return false
	}
	// A *url.Error is a failed request; the rest are a body cut short or
	// stalled while decoding. JSON content errors match none of these.
	return ue != nil || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) ||
		errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne)
}

// transientRetry counts consecutive transient fetch errors for one loop.
type transientRetry struct{ fails int }

// retry reports whether the loop should try again after err on its next tick,
// printing one line to stderr when it does. It is false for a permanent error
// or once maxTransientFailures consecutive transient errors have occurred.
func (t *transientRetry) retry(err error) bool {
	if !isTransient(err) {
		return false
	}
	t.fails++
	if t.fails >= maxTransientFailures {
		return false
	}
	fmt.Fprintf(stderr, "gitfab: transient error (attempt %d/%d): %v; retrying\n", t.fails+1, maxTransientFailures, err)
	return true
}

// ok records a successful fetch, resetting the consecutive-failure count.
func (t *transientRetry) ok() { t.fails = 0 }

type WorkflowRun struct {
	ID         int64     `json:"id"`
	Name       string    `json:"name"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	HeadBranch string    `json:"head_branch"`
	Event      string    `json:"event"`
	HTMLURL    string    `json:"html_url"`
	CreatedAt  time.Time `json:"created_at"`
}

type workflowRunsResponse struct {
	WorkflowRuns []WorkflowRun `json:"workflow_runs"`
}

func fetchWorkflowRuns(ctx context.Context, owner, repo, token, branch string) ([]WorkflowRun, error) {
	endpoint := fmt.Sprintf(ghAPIBase+"/repos/%s/%s/actions/runs?per_page=20", url.PathEscape(owner), url.PathEscape(repo))
	if branch != "" {
		endpoint += "&branch=" + url.QueryEscape(branch)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "gitfab")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := ghClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, &httpStatusError{StatusCode: resp.StatusCode, msg: fmt.Sprintf("github api %s: %s", resp.Status, strings.TrimSpace(string(body)))}
	}

	var out workflowRunsResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return out.WorkflowRuns, nil
}

// ListRuns fetches workflow runs once and writes them to out, then returns.
// With asJSON it emits the raw run objects; otherwise a plain table with no
// ANSI escapes, suitable for piping/grep.
func ListRuns(out io.Writer, owner, repo, token, branch string, asJSON bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	runs, err := fetchWorkflowRuns(ctx, owner, repo, token, branch)
	if err != nil {
		return err
	}
	return writeRuns(out, runs, asJSON)
}

// WaitRuns polls until all runs that were active during the wait have
// completed, prints a final summary, and reports whether they all passed.
// A run created after the wait started is judged even if it is first seen
// already completed; runs that finished before the wait started are ignored.
// If no run is watched within a short grace window it returns
// ErrNothingWatched (or success when allowEmpty is set).
func WaitRuns(out io.Writer, owner, repo, token, branch string, interval time.Duration, asJSON, allowEmpty bool) (allPassed bool, err error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	const graceTicks = 6
	watched := map[int64]bool{}
	start := time.Now()
	idle := 0
	var runs []WorkflowRun
	var retry transientRetry

	for {
		runs, err = fetchWorkflowRuns(ctx, owner, repo, token, branch)
		if err != nil {
			if ctx.Err() != nil {
				return false, nil
			}
			if !retry.retry(err) {
				return false, err
			}
			select {
			case <-ctx.Done():
				return false, nil
			case <-ticker.C:
			}
			continue
		}
		retry.ok()

		active := 0
		for _, r := range runs {
			if isActive(r.Status) {
				active++
				watched[r.ID] = true
			} else if createdSince(r.CreatedAt, start) {
				// Created after the wait began but first seen already
				// finished: it started and ended between polls. Judge it.
				watched[r.ID] = true
			}
		}

		if active == 0 {
			if len(watched) > 0 {
				break
			}
			idle++
			if idle >= graceTicks {
				fmt.Fprintln(summaryWriter(out, asJSON), "no active runs appeared")
				if err := writeRuns(out, runs, asJSON); err != nil {
					return false, err
				}
				if JudgeCurrent {
					return judgeCurrentRuns(out, runs, asJSON)
				}
				fmt.Fprintln(summaryWriter(out, asJSON), "RESULT: NONE")
				return nothingWatched("runs", allowEmpty)
			}
		}

		select {
		case <-ctx.Done():
			return false, nil
		case <-ticker.C:
		}
	}

	// Judge only the newest run of each workflow: an older run superseded by
	// a re-push (often cancelled by a concurrency group) is not a failure.
	judged := 0
	var failedNames []string
	for _, r := range latestRuns(runs) {
		if !watched[r.ID] {
			continue
		}
		judged++
		switch r.Conclusion {
		case "failure", "timed_out", "cancelled", "startup_failure":
			failedNames = append(failedNames, r.Name)
		}
	}
	if err := writeRuns(out, runs, asJSON); err != nil {
		return len(failedNames) == 0, err
	}
	sw := summaryWriter(out, asJSON)
	if len(failedNames) > 0 {
		fmt.Fprintf(sw, "\n%d watched run(s) failed\n", len(failedNames))
		fmt.Fprintf(sw, "RESULT: FAIL %d/%d: %s\n", len(failedNames), judged, strings.Join(failedNames, ", "))
		return false, nil
	}
	fmt.Fprintf(sw, "\nall %d watched run(s) passed\n", judged)
	fmt.Fprintf(sw, "RESULT: PASS %d/%d\n", judged, judged)
	return true, nil
}

// JudgeCurrent (-current) makes -wait judge the newest finished run of each
// workflow when no run starts within the grace window, instead of reporting
// that nothing was watched. Use it to ask "is this branch green now?"; leave
// it off for a gate straight after a push, where an earlier run must not
// count.
var JudgeCurrent bool

// judgeCurrentRuns reports the newest run of each workflow as it stands.
func judgeCurrentRuns(out io.Writer, runs []WorkflowRun, asJSON bool) (bool, error) {
	sw := summaryWriter(out, asJSON)
	latest := latestRuns(runs)
	if len(latest) == 0 {
		fmt.Fprintln(sw, "RESULT: NONE")
		return false, ErrNothingWatched
	}
	var failed []string
	for _, r := range latest {
		switch r.Conclusion {
		case "failure", "timed_out", "cancelled", "startup_failure":
			failed = append(failed, r.Name)
		}
	}
	if len(failed) > 0 {
		fmt.Fprintf(sw, "RESULT: FAIL %d/%d: %s (current)\n", len(failed), len(latest), strings.Join(failed, ", "))
		return false, nil
	}
	fmt.Fprintf(sw, "RESULT: PASS %d/%d (current)\n", len(latest), len(latest))
	return true, nil
}

// ShowHistory makes -once/-wait tables list every recent run instead of only
// the newest run of each workflow.
var ShowHistory bool

// latestRuns keeps the newest run (by creation time, then ID) of each
// workflow and event, in the order given, so superseded runs neither clutter
// the table nor decide the result.
func latestRuns(runs []WorkflowRun) []WorkflowRun {
	best := map[string]WorkflowRun{}
	for _, r := range runs {
		k := r.Name + "\x00" + r.Event
		b, ok := best[k]
		if !ok || r.CreatedAt.After(b.CreatedAt) || (r.CreatedAt.Equal(b.CreatedAt) && r.ID > b.ID) {
			best[k] = r
		}
	}
	out := make([]WorkflowRun, 0, len(best))
	for _, r := range runs {
		if best[r.Name+"\x00"+r.Event].ID == r.ID {
			out = append(out, r)
		}
	}
	return out
}

// ErrNothingWatched is returned by WaitRuns/WaitPipelines when no run or
// pipeline was watched or judged within the grace window.
var ErrNothingWatched = errors.New("no CI runs were watched")

// Exit codes for -wait.
const (
	ExitOK             = 0 // every watched run passed
	ExitFailed         = 1 // a watched run failed
	ExitNothingWatched = 2 // nothing appeared within the grace window
	ExitError          = 3 // gitfab itself failed (auth, API, bad target)
)

// stderr receives the nothing-watched notice; a variable so tests can capture it.
var stderr io.Writer = os.Stderr

// summaryWriter returns where the human -wait summary lines go: out normally,
// stderr with asJSON so that out carries exactly one JSON document.
func summaryWriter(out io.Writer, asJSON bool) io.Writer {
	if asJSON {
		return stderr
	}
	return out
}

// nothingWatched reports the empty outcome: ErrNothingWatched (exit 2), or
// success when allowEmpty is set. The notice is always printed to stderr.
func nothingWatched(kind string, allowEmpty bool) (bool, error) {
	if allowEmpty {
		fmt.Fprintf(stderr, "gitfab: no CI %s were watched; exiting 0 because -allow-empty is set\n", kind)
		return true, nil
	}
	fmt.Fprintf(stderr, "gitfab: no CI %s were watched within the grace window; exiting 2 (use -allow-empty to treat this as success)\n", kind)
	return false, ErrNothingWatched
}

// WaitExitCode maps a WaitRuns/WaitPipelines result to a process exit code.
// A non-nil returned error is a genuine failure the caller should report.
func WaitExitCode(allPassed bool, err error) (int, error) {
	switch {
	case errors.Is(err, ErrNothingWatched):
		return ExitNothingWatched, nil
	case err != nil:
		return ExitError, err
	case !allPassed:
		return ExitFailed, nil
	}
	return ExitOK, nil
}

// createdSince reports whether a run was created at or after the wait started
// (to the second, as the APIs timestamp), so a run that began and finished
// between polls is still judged while earlier history is ignored.
func createdSince(created, start time.Time) bool {
	return !created.Before(start.Truncate(time.Second))
}

func writeRuns(out io.Writer, runs []WorkflowRun, asJSON bool) error {
	if !ShowHistory {
		runs = latestRuns(runs)
	}
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(runs)
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "STATUS\tWORKFLOW\tBRANCH\tEVENT\tAGE\tID")
	for _, r := range runs {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\n",
			plainStatus(r), r.Name, r.HeadBranch, r.Event,
			humanAge(time.Since(r.CreatedAt)), r.ID)
	}
	return tw.Flush()
}

func plainStatus(r WorkflowRun) string {
	if isActive(r.Status) {
		return "* " + r.Status
	}
	if r.Conclusion == "" {
		return "- " + r.Status
	}
	return r.Conclusion
}

// WatchRuns polls GitHub Actions workflow runs and renders them until interrupted.
func WatchRuns(out io.Writer, owner, repo, token, branch string, interval time.Duration) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	const grace = 10 * time.Second
	graceUntil := time.Now().Add(grace)
	seenActive := false
	var retry transientRetry

	for {
		runs, err := fetchWorkflowRuns(ctx, owner, repo, token, branch)
		if err != nil {
			if ctx.Err() != nil {
				fmt.Fprintln(out)
				return nil
			}
			if !retry.retry(err) {
				return err
			}
			select {
			case <-ctx.Done():
				fmt.Fprintln(out)
				return nil
			case <-ticker.C:
			}
			continue
		}
		retry.ok()
		renderRuns(out, owner, repo, token, runs)

		active := 0
		for _, r := range runs {
			if isActive(r.Status) {
				active++
			}
		}
		if active > 0 {
			seenActive = true
		} else if seenActive {
			fmt.Fprintln(out, "\nAll builds finished.")
			return nil
		} else if time.Now().After(graceUntil) {
			fmt.Fprintln(out, "\nNo builds running.")
			return nil
		} else {
			fmt.Fprintln(out, colDim+"\n  waiting for builds to start..."+colReset)
		}

		select {
		case <-ctx.Done():
			fmt.Fprintln(out)
			return nil
		case <-ticker.C:
		}
	}
}

func isActive(status string) bool {
	switch status {
	case "queued", "in_progress", "waiting", "requested", "pending":
		return true
	}
	return false
}

func statusCell(r WorkflowRun) string {
	if isActive(r.Status) {
		return colYellow + "● " + r.Status + colReset
	}
	switch r.Conclusion {
	case "success":
		return colGreen + "✓ success" + colReset
	case "failure", "timed_out":
		return colRed + "✗ " + r.Conclusion + colReset
	case "":
		return colDim + "- " + r.Status + colReset
	default:
		return colDim + "- " + r.Conclusion + colReset
	}
}

func humanAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func renderRuns(out io.Writer, owner, repo, token string, runs []WorkflowRun) {
	fmt.Fprint(out, clearScr)
	fmt.Fprintf(out, "Watching %s/%s — Ctrl+C to stop\n\n", owner, repo)

	var active, done []WorkflowRun
	for _, r := range runs {
		if isActive(r.Status) {
			active = append(active, r)
		} else {
			done = append(done, r)
		}
	}
	if len(done) > 5 {
		done = done[:5]
	}
	display := append(active, done...)

	if len(display) == 0 {
		fmt.Fprintln(out, colDim+"  no workflow runs found"+colReset)
	} else {
		tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "STATUS\tWORKFLOW\tBRANCH\tEVENT\tAGE\tID")
		for _, r := range display {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\n",
				statusCell(r), r.Name, r.HeadBranch, r.Event,
				humanAge(time.Since(r.CreatedAt)), r.ID)
		}
		tw.Flush()
	}

	fmt.Fprintf(out, "\nUpdated %s", time.Now().Format("15:04:05"))
	if token == "" {
		fmt.Fprint(out, "  "+colDim+"(no GITHUB_TOKEN — public repos only, low rate limit)"+colReset)
	}
	fmt.Fprintln(out)
}

type jobStep struct {
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"`
}

type job struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	Conclusion  string    `json:"conclusion"`
	HTMLURL     string    `json:"html_url"`
	RunnerName  string    `json:"runner_name"`
	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at"`
	Steps       []jobStep `json:"steps"`
}

// neverRan reports a job that ended without a runner ever picking it up
// (typically cancelled after waiting for a runner): it has no log to show.
func (j job) neverRan() bool {
	return j.Conclusion == "cancelled" && j.RunnerName == "" && len(j.Steps) == 0
}

type jobsResponse struct {
	Jobs []job `json:"jobs"`
}

// ExplainFailure finds the most recent failed workflow run (optionally on a
// branch) and prints the failing job, step and the tail of its log.
func ExplainFailure(out io.Writer, owner, repo, token, branch string, tail int) error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	runs, err := fetchWorkflowRuns(ctx, owner, repo, token, branch)
	if err != nil {
		return err
	}
	// A cancelled run that a newer run of the same workflow replaced (a
	// concurrency group's cancel-in-progress) is not a failure to explain.
	newest := map[string]bool{}
	for _, r := range latestRuns(runs) {
		newest[r.Name+"\x00"+r.Event+"\x00"+fmt.Sprint(r.ID)] = true
	}
	var failed *WorkflowRun
	for i, r := range runs {
		if r.Status == "completed" && r.Conclusion != "success" && r.Conclusion != "skipped" && r.Conclusion != "" {
			if r.Conclusion == "cancelled" && !newest[r.Name+"\x00"+r.Event+"\x00"+fmt.Sprint(r.ID)] {
				continue
			}
			failed = &runs[i]
			break
		}
	}
	if failed == nil {
		fmt.Fprintln(out, "No failed runs found in the last 20.")
		return nil
	}

	fmt.Fprintf(out, "%s✗ %s%s  %s  (%s, %s ago)\n", colRed, failed.Name, colReset, failed.HeadBranch, failed.Conclusion, humanAge(time.Since(failed.CreatedAt)))
	fmt.Fprintf(out, "  %s%s%s\n\n", colDim, failed.HTMLURL, colReset)

	endpoint := fmt.Sprintf(ghAPIBase+"/repos/%s/%s/actions/runs/%d/jobs?per_page=50", url.PathEscape(owner), url.PathEscape(repo), failed.ID)
	resp, err := ghGet(ctx, endpoint, token)
	if err != nil {
		return err
	}
	var jr jobsResponse
	err = json.NewDecoder(resp.Body).Decode(&jr)
	resp.Body.Close()
	if err != nil {
		return fmt.Errorf("decode jobs: %w", err)
	}

	shown := 0
	for _, j := range jr.Jobs {
		if j.Conclusion == "success" || j.Conclusion == "skipped" {
			continue
		}
		shown++
		fmt.Fprintf(out, "%sJob:%s %s  →  %s%s%s\n", colYellow, colReset, j.Name, colDim, j.HTMLURL, colReset)
		for _, s := range j.Steps {
			if s.Conclusion != "success" && s.Conclusion != "skipped" && s.Conclusion != "" {
				fmt.Fprintf(out, "%sStep:%s %s (%s)\n", colYellow, colReset, s.Name, s.Conclusion)
			}
		}
		if j.neverRan() {
			var wait time.Duration
			if !j.StartedAt.IsZero() && j.CompletedAt.After(j.StartedAt) {
				wait = j.CompletedAt.Sub(j.StartedAt)
			}
			if wait >= time.Minute {
				fmt.Fprintf(out, "  %s(%s after waiting %s; no runner picked it up, so there is no log. Usually a runner shortage, not a code failure: re-run it)%s\n\n", colDim, j.Conclusion, humanAge(wait), colReset)
			} else {
				fmt.Fprintf(out, "  %s(%s before it started, so there is no log)%s\n\n", colDim, j.Conclusion, colReset)
			}
			continue
		}
		if err := printJobLogTail(ctx, out, owner, repo, token, j.ID, tail); err != nil {
			fmt.Fprintf(out, "  %scould not fetch log: %v%s\n", colDim, err, colReset)
		}
		fmt.Fprintln(out)
	}
	if shown == 0 {
		fmt.Fprintln(out, "  (no failed jobs reported — run may have been cancelled before jobs started)")
	}
	return nil
}

func printJobLogTail(ctx context.Context, out io.Writer, owner, repo, token string, jobID int64, tail int) error {
	endpoint := fmt.Sprintf(ghAPIBase+"/repos/%s/%s/actions/jobs/%d/logs", url.PathEscape(owner), url.PathEscape(repo), jobID)
	resp, err := ghGet(ctx, endpoint, token)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// Stop at the runner's post-job cleanup: it follows the failure and would
	// otherwise fill the tail with git config housekeeping.
	return printLogTailUntil(out, resp.Body, tail, func(l string) string { return sanitizeLog(stripLogTimestamp(l)) }, isPostJobCleanup)
}

// isPostJobCleanup matches the runner line that starts post-job cleanup.
func isPostJobCleanup(l string) bool {
	return strings.HasPrefix(strings.TrimSpace(stripLogTimestamp(l)), "Post job cleanup.")
}

func stripLogTimestamp(l string) string {
	if len(l) > 28 && l[4] == '-' && l[7] == '-' && l[10] == 'T' {
		if sp := strings.IndexByte(l, ' '); sp > 20 && sp < 40 {
			return l[sp+1:]
		}
	}
	return l
}

// sanitizeLog removes control characters (including ESC) from CI log lines so
// untrusted job output cannot inject terminal escape sequences. Tabs are kept.
func sanitizeLog(l string) string {
	return strings.Map(func(r rune) rune {
		if r == '	' {
			return r
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return -1
		}
		return r
	}, l)
}
