package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	gitfab "gitfab/src"
	"log"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

func main() {
	// Define CLI flags
	var (
		showVersion   = flag.Bool("version", false, "Show version information")
		showHelp      = flag.Bool("help", false, "Show help information")
		remoteName    = flag.String("remote", "origin", "Name of the remote to open")
		openPipeline  = flag.Bool("target", false, "Open pipeline/actions page (auto-detects based on platform)")
		openPipelineT = flag.Bool("t", false, "Shorthand for -target")
		watch         = flag.Bool("watch", false, "Watch running CI builds in the console (GitHub/GitLab)")
		watchW        = flag.Bool("w", false, "Shorthand for -watch")
		once          = flag.Bool("once", false, "Print CI build status once as a plain table and exit (GitHub/GitLab)")
		once1         = flag.Bool("1", false, "Shorthand for -once")
		asJSON        = flag.Bool("json", false, "Print CI build status as JSON instead of a table (with -once or -wait)")
		wait          = flag.Bool("wait", false, "Block until active CI runs finish, print result; exit 0 if all passed, 1 if a run failed, 2 if no run was watched (GitHub/GitLab)")
		allowEmpty    = flag.Bool("allow-empty", false, "With -wait, exit 0 instead of 2 when no run appeared within the grace window (notice still printed to stderr)")
		fail          = flag.Bool("fail", false, "Show the log tail of the most recent failed CI run (GitHub/GitLab)")
		failF         = flag.Bool("f", false, "Shorthand for -fail")
		failTail      = flag.Int("tail", 60, "Number of log lines to show per failed job with -fail")
		branch        = flag.String("branch", "", "Filter -watch/-once/-wait/-fail to runs on this branch")
		current       = flag.Bool("current", false, "With -wait, when no run starts within the grace window, judge the newest finished run of each workflow instead of exiting 2 (\"is it green now?\")")
		history       = flag.Bool("history", false, "With -once/-wait, list every recent run instead of only the newest run of each workflow")
	)
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: gitfab [flags] [target ...]")
		fmt.Fprintln(os.Stderr, "\nTargets (for -once/-wait/-fail; default is the current repository):")
		fmt.Fprintln(os.Stderr, "  owner/repo  owner/repo#PR  owner/repo@branch        GitHub")
		fmt.Fprintln(os.Stderr, "  host/group/project!MR  host/group/project@branch  GitLab")
		fmt.Fprintln(os.Stderr, "\nFlags:")
		flag.PrintDefaults()
	}

	flag.Parse()

	// Handle version flag
	if *showVersion {
		fmt.Printf("gitfab version %s\n", gitfab.Version)
		os.Exit(0)
	}

	// Handle help flag
	if *showHelp {
		fmt.Println("gitfab - Opens a git repository in a browser, or watches its CI builds")
		flag.CommandLine.SetOutput(os.Stdout)
		flag.Usage()
		os.Exit(0)
	}

	gitfab.ShowHistory = *history
	gitfab.JudgeCurrent = *current
	ciMode := *watch || *watchW || *once || *once1 || *asJSON || *wait || *fail || *failF

	// Named targets: no need to be inside the repository.
	if args := flag.Args(); len(args) > 0 {
		if !ciMode {
			fatal("targets need -once, -wait or -fail")
		}
		if *watch || *watchW {
			fatal("-watch takes no targets; use -wait or -once for named repositories")
		}
		targets := make([]gitfab.Target, 0, len(args))
		for _, a := range args {
			t, err := gitfab.ParseTarget(a)
			if err != nil {
				fatal("%v", err)
			}
			if t.Branch == "" && t.Number == 0 {
				t.Branch = *branch
			}
			targets = append(targets, t)
		}
		os.Exit(gitfab.RunTargets(os.Stdout, targets, runOptions(*wait, *fail || *failF, *asJSON, *allowEmpty, *failTail, true)))
	}

	// Find the Git repository starting from current directory
	path, err := os.Getwd()
	if err != nil {
		log.Fatalf("Failed to get current directory: %v", err)
	}

	repoPath, err := gitfab.FindGitRepository(path)
	if err != nil {
		log.Fatalf("Failed to find git repository: %v", err)
	}

	// Use git CLI to read remote URL - avoids go-git's strict config parsing
	// which fails on VS Code's PR extension entries like "merge = refs/pull/NNN/head"
	remoteURL, err := getRemoteURL(repoPath, *remoteName)
	if err != nil {
		log.Fatalf("Failed to get remote URL: %v", err)
	}

	if ciMode {
		t := gitfab.Target{Branch: *branch}
		switch gitfab.DetectPlatform(remoteURL) {
		case gitfab.PlatformGitHub:
			owner, repoName, err := gitfab.ParseOwnerRepo(remoteURL)
			if err != nil {
				fatal("Failed to parse owner/repo from remote: %v", err)
			}
			t.Platform, t.Owner, t.Repo = gitfab.PlatformGitHub, owner, repoName
		case gitfab.PlatformGitLab:
			host, projectPath, err := gitfab.ParseGitLabProject(remoteURL)
			if err != nil {
				fatal("Failed to parse project path from remote: %v", err)
			}
			t.Platform, t.Host, t.Project = gitfab.PlatformGitLab, host, projectPath
		default:
			fatal("-watch/-once/-wait/-fail only support GitHub and GitLab repositories")
		}

		if (*watch || *watchW) && !(*once || *once1 || *asJSON || *wait || *fail || *failF) {
			var err error
			if t.Platform == gitfab.PlatformGitHub {
				tokens := &gitfab.GitHubTokens{Env: os.Getenv("GITHUB_TOKEN")}
				err = gitfab.WatchRuns(os.Stdout, t.Owner, t.Repo, tokens.For(context.Background(), t.Owner, t.Repo), t.Branch, 5*time.Second)
			} else {
				err = gitfab.WatchPipelines(os.Stdout, t.Host, t.Project, os.Getenv("GITLAB_TOKEN"), t.Branch, 5*time.Second)
			}
			if err != nil {
				fatal("watch failed: %v", err)
			}
			return
		}
		os.Exit(gitfab.RunTargets(os.Stdout, []gitfab.Target{t}, runOptions(*wait, *fail || *failF, *asJSON, *allowEmpty, *failTail, false)))
	}

	// Determine which page to open
	var page gitfab.PageType
	if *openPipeline || *openPipelineT {
		page = gitfab.PagePipeline
	} else {
		page = gitfab.PageRepo
	}

	openBrowser(remoteURL, page)
}

// getRemoteURL uses git CLI to get the remote URL, avoiding go-git's strict
// config parsing which fails on VS Code GitHub PR extension entries.
// runOptions builds the per-target options from the CI flags. -fail wins
// over -wait, which wins over -once, matching the old precedence.
func runOptions(wait, fail, asJSON, allowEmpty bool, tail int, headers bool) gitfab.RunOptions {
	mode := gitfab.ModeOnce
	switch {
	case fail:
		mode = gitfab.ModeFail
	case wait:
		mode = gitfab.ModeWait
	}
	return gitfab.RunOptions{
		Mode:       mode,
		JSON:       asJSON,
		AllowEmpty: allowEmpty,
		Tail:       tail,
		Interval:   5 * time.Second,
		GitHub:     &gitfab.GitHubTokens{Env: os.Getenv("GITHUB_TOKEN")},
		GitLab:     os.Getenv("GITLAB_TOKEN"),
		Headers:    headers,
	}
}

// fatal reports a gitfab error and exits with ExitError, so a caller can tell
// it apart from a failed CI run (exit 1).
func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "gitfab: "+format+"\n", a...)
	os.Exit(gitfab.ExitError)
}

func getRemoteURL(repoPath, remoteName string) (string, error) {
	cmd := exec.Command("git", "-C", repoPath, "config", "--get", fmt.Sprintf("remote.%s.url", remoteName))
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("remote '%s' not found", remoteName)
	}
	url := strings.TrimSpace(out.String())
	if url == "" {
		return "", fmt.Errorf("remote '%s' has no URL configured", remoteName)
	}
	return url, nil
}

func openBrowser(origin string, page gitfab.PageType) {
	var err error

	urlStr := gitfab.TranslateGit2UrlWithPage(origin, page)

	// SECURITY: Validate URL before passing to exec to prevent command injection
	parsedURL, err := url.Parse(urlStr)
	if err != nil {
		log.Fatalf("Invalid URL: %v", err)
	}

	// Whitelist allowed schemes
	allowedSchemes := map[string]bool{
		"http":  true,
		"https": true,
	}
	if !allowedSchemes[parsedURL.Scheme] {
		log.Fatalf("Unsupported URL scheme: %s (allowed: http, https)", parsedURL.Scheme)
	}

	// Additional validation - check for dangerous characters
	dangerousChars := []string{"`", "$", "(", ")", ";", "&", "|", "<", ">", "\n", "\r"}
	for _, char := range dangerousChars {
		if strings.Contains(urlStr, char) {
			log.Fatalf("URL contains dangerous characters: %s", char)
		}
	}

	// Re-encode the URL for safety
	safeURL := parsedURL.String()

	switch runtime.GOOS {
	case "linux":
		err = exec.Command("xdg-open", safeURL).Start()
	case "windows":
		err = exec.Command("rundll32", "url.dll,FileProtocolHandler", safeURL).Start()
	case "darwin":
		log.Printf("opening %s in browser", safeURL)
		err = exec.Command("open", safeURL).Start()
	default:
		err = fmt.Errorf("unsupported platform")
	}
	if err != nil {
		log.Fatal(err)
	}

}
