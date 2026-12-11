package gitfab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strings"
	"text/tabwriter"
	"time"
)

// ParseGitLabProject extracts the host and full project path (e.g.
// "ocpo-it/cybernova/cybernova-poc") from a git remote URL. GitLab project
// paths may be arbitrarily nested, unlike GitHub's owner/repo pair.
func ParseGitLabProject(remoteURL string) (host, projectPath string, err error) {
	httpsURL := TranslateGit2Url(remoteURL)
	u, err := url.Parse(httpsURL)
	if err != nil {
		return "", "", fmt.Errorf("parse remote url: %w", err)
	}
	path := strings.Trim(u.Path, "/")
	if path == "" {
		return "", "", fmt.Errorf("could not determine project path from %q", remoteURL)
	}
	return u.Host, path, nil
}

// trustedGitLabHost reports whether the GitLab token may be sent to host.
// The host comes from the repo's own git remote, so it is untrusted: only
// gitlab.com, code.pan.run and hosts listed in GITFAB_GITLAB_HOSTS
// (comma-separated) receive credentials.
func trustedGitLabHost(host string) bool {
	h := strings.ToLower(host)
	if u, err := url.Parse("https://" + host); err == nil {
		h = strings.ToLower(u.Hostname())
	}
	if h == "gitlab.com" || h == "code.pan.run" {
		return true
	}
	for _, t := range strings.Split(os.Getenv("GITFAB_GITLAB_HOSTS"), ",") {
		if t = strings.ToLower(strings.TrimSpace(t)); t != "" && (t == h || t == strings.ToLower(host)) {
			return true
		}
	}
	return false
}

// glClient drops the token if a redirect leaves the original host.
var glClient = &http.Client{
	Timeout: httpTimeout,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if req.URL.Host != via[0].URL.Host {
			req.Header.Del("PRIVATE-TOKEN")
		}
		return nil
	},
}

func glGet(ctx context.Context, host, endpoint, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/api/v4"+endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "gitfab")
	if token != "" {
		if trustedGitLabHost(host) {
			req.Header.Set("PRIVATE-TOKEN", token)
		} else {
			fmt.Fprintf(os.Stderr, "gitfab: not sending GITLAB_TOKEN to untrusted host %q (add it to GITFAB_GITLAB_HOSTS to allow)\n", host)
		}
	}
	resp, err := glClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, &httpStatusError{StatusCode: resp.StatusCode, msg: fmt.Sprintf("gitlab api %s %s: %s", endpoint, resp.Status, strings.TrimSpace(string(body)))}
	}
	return resp, nil
}

type Pipeline struct {
	ID        int64     `json:"id"`
	Status    string    `json:"status"`
	Ref       string    `json:"ref"`
	SHA       string    `json:"sha"`
	Source    string    `json:"source"`
	WebURL    string    `json:"web_url"`
	CreatedAt time.Time `json:"created_at"`
}

func fetchPipelinesByRef(ctx context.Context, host, projectPath, token, ref string) ([]Pipeline, error) {
	endpoint := fmt.Sprintf("/projects/%s/pipelines?per_page=20&order_by=id&sort=desc", url.PathEscape(projectPath))
	if ref != "" {
		endpoint += "&ref=" + url.QueryEscape(ref)
	}
	resp, err := glGet(ctx, host, endpoint, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out []Pipeline
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode pipelines: %w", err)
	}
	return out, nil
}

type glMR struct {
	IID int64 `json:"iid"`
}

// mrRefsForBranch returns the detached-MR-pipeline refs
// (refs/merge-requests/<iid>/head) for any open MR whose source_branch is
// branch. GitLab files MR-event pipelines under that ref, not the branch ref,
// so a plain ?ref=<branch> query misses them.
func mrRefsForBranch(ctx context.Context, host, projectPath, token, branch string) []string {
	endpoint := fmt.Sprintf("/projects/%s/merge_requests?state=opened&source_branch=%s",
		url.PathEscape(projectPath), url.QueryEscape(branch))
	resp, err := glGet(ctx, host, endpoint, token)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var mrs []glMR
	if json.NewDecoder(resp.Body).Decode(&mrs) != nil {
		return nil
	}
	refs := make([]string, 0, len(mrs))
	for _, m := range mrs {
		refs = append(refs, fmt.Sprintf("refs/merge-requests/%d/head", m.IID))
	}
	return refs
}

func fetchPipelines(ctx context.Context, host, projectPath, token, branch string) ([]Pipeline, error) {
	out, err := fetchPipelinesByRef(ctx, host, projectPath, token, branch)
	if err != nil {
		return nil, err
	}
	if branch == "" {
		return out, nil
	}
	seen := make(map[int64]bool, len(out))
	for _, p := range out {
		seen[p.ID] = true
	}
	for _, ref := range mrRefsForBranch(ctx, host, projectPath, token, branch) {
		extra, err := fetchPipelinesByRef(ctx, host, projectPath, token, ref)
		if err != nil {
			continue
		}
		for _, p := range extra {
			if !seen[p.ID] {
				out = append(out, p)
				seen[p.ID] = true
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out, nil
}

func glIsActive(status string) bool {
	switch status {
	case "created", "waiting_for_resource", "preparing", "pending", "running", "scheduled":
		return true
	}
	return false
}

func glStatusCell(p Pipeline) string {
	if glIsActive(p.Status) {
		return colYellow + "● " + p.Status + colReset
	}
	switch p.Status {
	case "success":
		return colGreen + "✓ success" + colReset
	case "failed":
		return colRed + "✗ failed" + colReset
	default:
		return colDim + "- " + p.Status + colReset
	}
}

func glPlainStatus(p Pipeline) string {
	if glIsActive(p.Status) {
		return "* " + p.Status
	}
	return p.Status
}

func writePipelines(out io.Writer, pipes []Pipeline, asJSON bool) error {
	if !ShowHistory {
		pipes = latestPipelines(pipes)
	}
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(pipes)
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "STATUS\tREF\tSOURCE\tSHA\tAGE\tID")
	for _, p := range pipes {
		sha := p.SHA
		if len(sha) > 8 {
			sha = sha[:8]
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\n",
			glPlainStatus(p), p.Ref, p.Source, sha,
			humanAge(time.Since(p.CreatedAt)), p.ID)
	}
	return tw.Flush()
}

// ListPipelines fetches pipelines once and writes them to out.
func ListPipelines(out io.Writer, host, projectPath, token, branch string, asJSON bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pipes, err := fetchPipelines(ctx, host, projectPath, token, branch)
	if err != nil {
		return err
	}
	return writePipelines(out, pipes, asJSON)
}

// WaitPipelines polls until all pipelines that were active during the wait
// have completed, prints a final summary, and reports whether they all passed.
// A pipeline created after the wait started is judged even if it is first seen
// already completed; pipelines that finished before the wait started are
// ignored. If none is watched within the grace window it returns
// ErrNothingWatched (or success when allowEmpty is set).
func WaitPipelines(out io.Writer, host, projectPath, token, branch string, interval time.Duration, asJSON, allowEmpty bool) (allPassed bool, err error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	const graceTicks = 6
	watched := map[int64]bool{}
	start := time.Now()
	idle := 0
	var pipes []Pipeline
	var retry transientRetry

	for {
		pipes, err = fetchPipelines(ctx, host, projectPath, token, branch)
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
		for _, p := range pipes {
			if glIsActive(p.Status) {
				active++
				watched[p.ID] = true
			} else if createdSince(p.CreatedAt, start) {
				// Created after the wait began but first seen already
				// finished: it started and ended between polls. Judge it.
				watched[p.ID] = true
			}
		}

		if active == 0 {
			if len(watched) > 0 {
				break
			}
			idle++
			if idle >= graceTicks {
				fmt.Fprintln(summaryWriter(out, asJSON), "no active pipelines appeared")
				if err := writePipelines(out, pipes, asJSON); err != nil {
					return false, err
				}
				if JudgeCurrent {
					return judgeCurrentPipelines(out, pipes, asJSON)
				}
				fmt.Fprintln(summaryWriter(out, asJSON), "RESULT: NONE")
				return nothingWatched("pipelines", allowEmpty)
			}
		}

		select {
		case <-ctx.Done():
			return false, nil
		case <-ticker.C:
		}
	}

	// Judge only the newest pipeline per ref and source: an older one
	// superseded by a re-push (often auto-cancelled) is not a failure.
	judged := 0
	var failedIDs []string
	for _, p := range latestPipelines(pipes) {
		if !watched[p.ID] {
			continue
		}
		judged++
		if p.Status == "failed" || p.Status == "canceled" {
			failedIDs = append(failedIDs, fmt.Sprintf("#%d %s", p.ID, p.Ref))
		}
	}
	if err := writePipelines(out, pipes, asJSON); err != nil {
		return len(failedIDs) == 0, err
	}
	sw := summaryWriter(out, asJSON)
	if len(failedIDs) > 0 {
		fmt.Fprintf(sw, "\n%d watched pipeline(s) failed\n", len(failedIDs))
		fmt.Fprintf(sw, "RESULT: FAIL %d/%d: %s\n", len(failedIDs), judged, strings.Join(failedIDs, ", "))
		return false, nil
	}
	fmt.Fprintf(sw, "\nall %d watched pipeline(s) passed\n", judged)
	fmt.Fprintf(sw, "RESULT: PASS %d/%d\n", judged, judged)
	return true, nil
}

// judgeCurrentPipelines reports the newest pipeline of each ref and source as
// it stands (see JudgeCurrent).
func judgeCurrentPipelines(out io.Writer, pipes []Pipeline, asJSON bool) (bool, error) {
	sw := summaryWriter(out, asJSON)
	latest := latestPipelines(pipes)
	if len(latest) == 0 {
		fmt.Fprintln(sw, "RESULT: NONE")
		return false, ErrNothingWatched
	}
	var failed []string
	for _, p := range latest {
		if p.Status == "failed" || p.Status == "canceled" {
			failed = append(failed, fmt.Sprintf("#%d %s", p.ID, p.Ref))
		}
	}
	if len(failed) > 0 {
		fmt.Fprintf(sw, "RESULT: FAIL %d/%d: %s (current)\n", len(failed), len(latest), strings.Join(failed, ", "))
		return false, nil
	}
	fmt.Fprintf(sw, "RESULT: PASS %d/%d (current)\n", len(latest), len(latest))
	return true, nil
}

// latestPipelines keeps the newest pipeline (highest ID) for each ref and
// source, in the order given.
func latestPipelines(pipes []Pipeline) []Pipeline {
	best := map[string]int64{}
	for _, p := range pipes {
		k := p.Ref + "\x00" + p.Source
		if p.ID > best[k] {
			best[k] = p.ID
		}
	}
	out := make([]Pipeline, 0, len(best))
	for _, p := range pipes {
		if best[p.Ref+"\x00"+p.Source] == p.ID {
			out = append(out, p)
		}
	}
	return out
}

// WatchPipelines polls GitLab pipelines and renders them until interrupted or
// all active pipelines finish.
func WatchPipelines(out io.Writer, host, projectPath, token, branch string, interval time.Duration) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	const grace = 10 * time.Second
	graceUntil := time.Now().Add(grace)
	seenActive := false
	var retry transientRetry

	for {
		pipes, err := fetchPipelines(ctx, host, projectPath, token, branch)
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
		renderPipelines(out, host, projectPath, token, pipes)

		active := 0
		for _, p := range pipes {
			if glIsActive(p.Status) {
				active++
			}
		}
		if active > 0 {
			seenActive = true
		} else if seenActive {
			fmt.Fprintln(out, "\nAll pipelines finished.")
			return nil
		} else if time.Now().After(graceUntil) {
			fmt.Fprintln(out, "\nNo pipelines running.")
			return nil
		} else {
			fmt.Fprintln(out, colDim+"\n  waiting for pipelines to start..."+colReset)
		}

		select {
		case <-ctx.Done():
			fmt.Fprintln(out)
			return nil
		case <-ticker.C:
		}
	}
}

func renderPipelines(out io.Writer, host, projectPath, token string, pipes []Pipeline) {
	fmt.Fprint(out, clearScr)
	fmt.Fprintf(out, "Watching %s/%s — Ctrl+C to stop\n\n", host, projectPath)

	var active, done []Pipeline
	for _, p := range pipes {
		if glIsActive(p.Status) {
			active = append(active, p)
		} else {
			done = append(done, p)
		}
	}
	if len(done) > 5 {
		done = done[:5]
	}
	display := append(active, done...)

	if len(display) == 0 {
		fmt.Fprintln(out, colDim+"  no pipelines found"+colReset)
	} else {
		tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "STATUS\tREF\tSOURCE\tSHA\tAGE\tID")
		for _, p := range display {
			sha := p.SHA
			if len(sha) > 8 {
				sha = sha[:8]
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\n",
				glStatusCell(p), p.Ref, p.Source, sha,
				humanAge(time.Since(p.CreatedAt)), p.ID)
		}
		tw.Flush()
	}

	fmt.Fprintf(out, "\nUpdated %s", time.Now().Format("15:04:05"))
	if token == "" {
		fmt.Fprint(out, "  "+colDim+"(no GITLAB_TOKEN — public projects only)"+colReset)
	}
	fmt.Fprintln(out)
}

type glJob struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Stage  string `json:"stage"`
	Status string `json:"status"`
	WebURL string `json:"web_url"`
}

// ExplainPipelineFailure finds the most recent failed pipeline (optionally on
// a branch) and prints each failing job with the tail of its trace.
func ExplainPipelineFailure(out io.Writer, host, projectPath, token, branch string, tail int) error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	pipes, err := fetchPipelines(ctx, host, projectPath, token, branch)
	if err != nil {
		return err
	}
	var failed *Pipeline
	for i, p := range pipes {
		if p.Status == "failed" || p.Status == "canceled" {
			failed = &pipes[i]
			break
		}
	}
	if failed == nil {
		fmt.Fprintln(out, "No failed pipelines found in the last 20.")
		return nil
	}

	fmt.Fprintf(out, "%s✗ pipeline #%d%s  %s  (%s, %s ago)\n", colRed, failed.ID, colReset, failed.Ref, failed.Status, humanAge(time.Since(failed.CreatedAt)))
	fmt.Fprintf(out, "  %s%s%s\n\n", colDim, failed.WebURL, colReset)

	endpoint := fmt.Sprintf("/projects/%s/pipelines/%d/jobs?per_page=100&include_retried=false", url.PathEscape(projectPath), failed.ID)
	resp, err := glGet(ctx, host, endpoint, token)
	if err != nil {
		return err
	}
	var jobs []glJob
	err = json.NewDecoder(resp.Body).Decode(&jobs)
	resp.Body.Close()
	if err != nil {
		return fmt.Errorf("decode jobs: %w", err)
	}

	shown := 0
	for _, j := range jobs {
		if j.Status == "success" || j.Status == "skipped" || j.Status == "manual" || j.Status == "created" {
			continue
		}
		shown++
		fmt.Fprintf(out, "%sJob:%s [%s] %s  →  %s%s%s\n", colYellow, colReset, j.Stage, j.Name, colDim, j.WebURL, colReset)
		if err := printGLJobTrace(ctx, out, host, projectPath, token, j.ID, tail); err != nil {
			fmt.Fprintf(out, "  %scould not fetch trace: %v%s\n", colDim, err, colReset)
		}
		fmt.Fprintln(out)
	}
	if shown == 0 {
		fmt.Fprintln(out, "  (no failed jobs reported — pipeline may have been cancelled before jobs started)")
	}
	return nil
}

func printGLJobTrace(ctx context.Context, out io.Writer, host, projectPath, token string, jobID int64, tail int) error {
	endpoint := fmt.Sprintf("/projects/%s/jobs/%d/trace", url.PathEscape(projectPath), jobID)
	resp, err := glGet(ctx, host, endpoint, token)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return printLogTail(out, resp.Body, tail, sanitizeLog)
}
