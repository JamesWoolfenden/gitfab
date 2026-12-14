package gitfab

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Target is one repository (and optionally one branch, PR or MR) to report
// on. With no targets on the command line gitfab builds a single Target from
// the current repository's remote.
type Target struct {
	Platform Platform
	// GitHub
	Owner, Repo string
	// GitLab
	Host, Project string

	Branch string
	// Number is a GitHub PR or GitLab MR number; its source branch is looked
	// up by Resolve.
	Number int
	// Label is how the target was written on the command line, used in
	// headers and the overall result. Empty for the implicit current repo.
	Label string
}

// ParseTarget reads a command-line target:
//
//	owner/repo            GitHub repository (github.com/ prefix optional)
//	owner/repo#123        GitHub pull request 123
//	owner/repo@branch     GitHub repository, one branch
//	host/group/proj!12    GitLab merge request 12 (host first, e.g. gitlab.com)
//	host/group/proj@br    GitLab project, one branch
//
// A first path segment containing a dot (other than github.com) is a GitLab
// host. #N is accepted for GitLab too.
func ParseTarget(arg string) (Target, error) {
	t := Target{Label: arg}
	s := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(arg, "https://"), "http://"), "/")

	// Split off @branch, then #N / !N.
	if i := strings.LastIndex(s, "@"); i > 0 {
		t.Branch, s = s[i+1:], s[:i]
		if t.Branch == "" {
			return Target{}, fmt.Errorf("target %q: empty branch after @", arg)
		}
	}
	if i := strings.LastIndexAny(s, "#!"); i > 0 {
		n, err := strconv.Atoi(s[i+1:])
		if err != nil || n <= 0 {
			return Target{}, fmt.Errorf("target %q: %q is not a PR/MR number", arg, s[i+1:])
		}
		if t.Branch != "" {
			return Target{}, fmt.Errorf("target %q: give a branch or a PR/MR number, not both", arg)
		}
		t.Number, s = n, s[:i]
	}

	parts := strings.Split(s, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return Target{}, fmt.Errorf("target %q: bad path", arg)
		}
	}
	if len(parts) > 0 && parts[0] == "github.com" {
		parts = parts[1:]
	} else if len(parts) > 0 && strings.Contains(parts[0], ".") {
		if len(parts) < 3 {
			return Target{}, fmt.Errorf("target %q: want host/group/project", arg)
		}
		t.Platform, t.Host, t.Project = PlatformGitLab, parts[0], strings.Join(parts[1:], "/")
		if !trustedGitLabHost(t.Host) {
			return Target{}, fmt.Errorf("target %q: %s is not a trusted GitLab host", arg, t.Host)
		}
		return t, nil
	}
	if len(parts) != 2 {
		return Target{}, fmt.Errorf("target %q: want owner/repo", arg)
	}
	t.Platform, t.Owner, t.Repo = PlatformGitHub, parts[0], parts[1]
	return t, nil
}

// String names the target for headers: the label, or owner/repo when the
// target came from the current directory.
func (t Target) String() string {
	if t.Label != "" {
		return t.Label
	}
	if t.Platform == PlatformGitLab {
		return t.Host + "/" + t.Project
	}
	return t.Owner + "/" + t.Repo
}

// Resolve looks up the source branch of a PR/MR target.
func (t *Target) Resolve(ctx context.Context, token string) error {
	if t.Number == 0 {
		return nil
	}
	switch t.Platform {
	case PlatformGitHub:
		endpoint := fmt.Sprintf(ghAPIBase+"/repos/%s/%s/pulls/%d", url.PathEscape(t.Owner), url.PathEscape(t.Repo), t.Number)
		resp, err := ghGet(ctx, endpoint, token)
		if err != nil {
			return fmt.Errorf("%s: look up pull request: %w", t, err)
		}
		defer resp.Body.Close()
		var pr struct {
			Head struct {
				Ref string `json:"ref"`
			} `json:"head"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&pr); err != nil || pr.Head.Ref == "" {
			return fmt.Errorf("%s: pull request has no head branch", t)
		}
		t.Branch = pr.Head.Ref
	case PlatformGitLab:
		endpoint := fmt.Sprintf("/projects/%s/merge_requests/%d", url.PathEscape(t.Project), t.Number)
		resp, err := glGet(ctx, t.Host, endpoint, token)
		if err != nil {
			return fmt.Errorf("%s: look up merge request: %w", t, err)
		}
		defer resp.Body.Close()
		var mr struct {
			SourceBranch string `json:"source_branch"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&mr); err != nil || mr.SourceBranch == "" {
			return fmt.Errorf("%s: merge request has no source branch", t)
		}
		t.Branch = mr.SourceBranch
	}
	return nil
}

// ghAuthToken runs `gh auth token` with GITHUB_TOKEN and GH_TOKEN removed, so
// it returns gh's stored login rather than echoing the environment token. It
// is a variable so tests can stub it.
var ghAuthToken = func() string {
	path, err := exec.LookPath("gh")
	if err != nil {
		return ""
	}
	cmd := exec.Command(path, "auth", "token")
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GITHUB_TOKEN=") && !strings.HasPrefix(kv, "GH_TOKEN=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	if cmd.Run() != nil {
		return ""
	}
	return strings.TrimSpace(out.String())
}

// GitHubTokens picks a token per repository: GITHUB_TOKEN when it can read
// the repository, otherwise gh's own login (`gh auth token`) when that can.
// An environment token often lacks access to an organisation's repositories
// (fine-grained or SSO-unauthorised), which used to surface as a 404. Each
// repository is checked once, even when several targets share it.
type GitHubTokens struct {
	Env string

	once sync.Once
	gh   string
	mu   sync.Mutex
	memo map[string]*repoToken
}

type repoToken struct {
	once sync.Once
	tok  string
}

// For returns the token to use for owner/repo, noting a fallback on stderr.
func (g *GitHubTokens) For(ctx context.Context, owner, repo string) string {
	key := owner + "/" + repo
	g.mu.Lock()
	if g.memo == nil {
		g.memo = map[string]*repoToken{}
	}
	rt, ok := g.memo[key]
	if !ok {
		rt = &repoToken{}
		g.memo[key] = rt
	}
	g.mu.Unlock()

	rt.once.Do(func() {
		rt.tok = g.Env
		if g.Env != "" && canReadRepo(ctx, owner, repo, g.Env) {
			return
		}
		g.once.Do(func() { g.gh = ghAuthToken() })
		if g.gh != "" && g.gh != g.Env && canReadRepo(ctx, owner, repo, g.gh) {
			if g.Env != "" {
				fmt.Fprintf(stderr, "gitfab: GITHUB_TOKEN cannot read %s; using gh auth token\n", key)
			}
			rt.tok = g.gh
		}
	})
	return rt.tok
}

func canReadRepo(ctx context.Context, owner, repo, token string) bool {
	endpoint := fmt.Sprintf(ghAPIBase+"/repos/%s/%s", url.PathEscape(owner), url.PathEscape(repo))
	resp, err := ghGet(ctx, endpoint, token)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return true
}

// Mode is what to do with each target.
type Mode int

const (
	ModeWait Mode = iota
	ModeOnce
	ModeFail
)

// RunOptions are the flags that apply to every target.
type RunOptions struct {
	Mode       Mode
	JSON       bool
	AllowEmpty bool
	Tail       int
	Interval   time.Duration
	GitHub     *GitHubTokens
	GitLab     string
	// Headers prints "== target" before each target's output. On whenever a
	// target was named on the command line.
	Headers bool
}

type targetResult struct {
	t    Target
	out  bytes.Buffer
	code int
	err  error
}

// RunTargets runs the mode against every target and returns the process exit
// code: ExitError if any target errored, else ExitFailed if any failed, else
// ExitNothingWatched if any watched nothing, else ExitOK. Waits run
// concurrently and each target's output is printed as a block when it
// finishes; -once and -fail run in order.
func RunTargets(out io.Writer, targets []Target, o RunOptions) int {
	results := make([]*targetResult, len(targets))
	for i, t := range targets {
		results[i] = &targetResult{t: t}
	}

	run := func(r *targetResult) {
		var w io.Writer = &r.out
		r.code, r.err = runOne(w, &r.t, o)
	}

	var printMu sync.Mutex
	emit := func(r *targetResult) {
		if o.JSON && len(targets) > 1 {
			return // printed together at the end
		}
		printMu.Lock()
		defer printMu.Unlock()
		if o.Headers {
			fmt.Fprintf(out, "== %s", r.t)
			if r.t.Branch != "" && r.t.Branch != labelBranch(r.t.Label) {
				fmt.Fprintf(out, " (%s)", r.t.Branch)
			}
			fmt.Fprintln(out)
		}
		_, _ = out.Write(r.out.Bytes())
		if r.err != nil {
			fmt.Fprintf(summaryWriter(out, o.JSON), "RESULT: ERROR %v\n", r.err)
		}
		if o.Headers && len(targets) > 1 {
			fmt.Fprintln(out)
		}
	}

	if o.Mode == ModeWait && len(targets) > 1 {
		var wg sync.WaitGroup
		for _, r := range results {
			wg.Add(1)
			go func(r *targetResult) {
				defer wg.Done()
				run(r)
				emit(r)
			}(r)
		}
		wg.Wait()
	} else {
		for _, r := range results {
			run(r)
			emit(r)
		}
	}

	if o.JSON && len(targets) > 1 {
		writeTargetsJSON(out, results)
	}

	code := ExitOK
	var failed []string
	for _, r := range results {
		code = worseExit(code, r.code)
		if r.code != ExitOK {
			failed = append(failed, fmt.Sprintf("%s (%s)", r.t, exitWord(r.code)))
		}
	}
	if len(targets) > 1 && o.Mode == ModeWait {
		sw := summaryWriter(out, o.JSON)
		if len(failed) == 0 {
			fmt.Fprintf(sw, "RESULT: PASS %d/%d targets\n", len(targets), len(targets))
		} else {
			fmt.Fprintf(sw, "RESULT: %s %d/%d targets: %s\n", strings.ToUpper(exitWord(code)), len(failed), len(targets), strings.Join(failed, ", "))
		}
	}
	return code
}

// labelBranch returns the @branch written in a label, so the header doesn't
// repeat it.
func labelBranch(label string) string {
	if i := strings.LastIndex(label, "@"); i >= 0 {
		return label[i+1:]
	}
	return ""
}

func runOne(out io.Writer, t *Target, o RunOptions) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	switch t.Platform {
	case PlatformGitHub:
		token := ""
		if o.GitHub != nil {
			token = o.GitHub.For(ctx, t.Owner, t.Repo)
		}
		if err := t.Resolve(ctx, token); err != nil {
			return ExitError, err
		}
		switch o.Mode {
		case ModeWait:
			return WaitExitCode(WaitRuns(out, t.Owner, t.Repo, token, t.Branch, o.Interval, o.JSON, o.AllowEmpty))
		case ModeOnce:
			return errCode(ListRuns(out, t.Owner, t.Repo, token, t.Branch, o.JSON))
		default:
			return errCode(ExplainFailure(out, t.Owner, t.Repo, token, t.Branch, o.Tail))
		}
	case PlatformGitLab:
		if err := t.Resolve(ctx, o.GitLab); err != nil {
			return ExitError, err
		}
		switch o.Mode {
		case ModeWait:
			return WaitExitCode(WaitPipelines(out, t.Host, t.Project, o.GitLab, t.Branch, o.Interval, o.JSON, o.AllowEmpty))
		case ModeOnce:
			return errCode(ListPipelines(out, t.Host, t.Project, o.GitLab, t.Branch, o.JSON))
		default:
			return errCode(ExplainPipelineFailure(out, t.Host, t.Project, o.GitLab, t.Branch, o.Tail))
		}
	}
	return ExitError, fmt.Errorf("%s: only GitHub and GitLab repositories are supported", t)
}

func errCode(err error) (int, error) {
	if err != nil {
		return ExitError, err
	}
	return ExitOK, nil
}

// worseExit orders outcomes: error > failed > nothing watched > ok.
func worseExit(a, b int) int {
	rank := func(c int) int {
		switch c {
		case ExitError:
			return 3
		case ExitFailed:
			return 2
		case ExitNothingWatched:
			return 1
		}
		return 0
	}
	if rank(b) > rank(a) {
		return b
	}
	return a
}

func exitWord(code int) string {
	switch code {
	case ExitOK:
		return "pass"
	case ExitFailed:
		return "fail"
	case ExitNothingWatched:
		return "none"
	}
	return "error"
}

// writeTargetsJSON prints one JSON array for several targets. Each element
// carries the target, branch, result and the target's own JSON output (the
// runs or pipelines array) unchanged.
func writeTargetsJSON(out io.Writer, results []*targetResult) {
	type entry struct {
		Target string          `json:"target"`
		Branch string          `json:"branch,omitempty"`
		Result string          `json:"result"`
		Error  string          `json:"error,omitempty"`
		Data   json.RawMessage `json:"data,omitempty"`
	}
	entries := make([]entry, 0, len(results))
	for _, r := range results {
		e := entry{Target: r.t.String(), Branch: r.t.Branch, Result: exitWord(r.code)}
		if r.err != nil {
			e.Error = r.err.Error()
		}
		if b := bytes.TrimSpace(r.out.Bytes()); json.Valid(b) {
			e.Data = b
		}
		entries = append(entries, e)
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	_ = enc.Encode(entries)
}
