package main

import (
	"bytes"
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
	)

	flag.Parse()

	// Handle version flag
	if *showVersion {
		fmt.Printf("gitfab version %s\n", gitfab.Version)
		os.Exit(0)
	}

	// Handle help flag
	if *showHelp {
		fmt.Println("gitfab - Opens a git repository in a browser, or watches its CI builds")
		fmt.Println("\nUsage:")
		fmt.Println("  gitfab [flags]")
		fmt.Println("\nFlags:")
		flag.PrintDefaults()
		os.Exit(0)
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

	if *watch || *watchW || *once || *once1 || *asJSON || *wait || *fail || *failF {
		switch gitfab.DetectPlatform(remoteURL) {
		case gitfab.PlatformGitHub:
			owner, repoName, err := gitfab.ParseOwnerRepo(remoteURL)
			if err != nil {
				log.Fatalf("Failed to parse owner/repo from remote: %v", err)
			}
			token := os.Getenv("GITHUB_TOKEN")
			switch {
			case *fail || *failF:
				if err := gitfab.ExplainFailure(os.Stdout, owner, repoName, token, *branch, *failTail); err != nil {
					log.Fatalf("fail report failed: %v", err)
				}
			case *wait:
				ok, err := gitfab.WaitRuns(os.Stdout, owner, repoName, token, *branch, 5*time.Second, *asJSON, *allowEmpty)
				code, err := gitfab.WaitExitCode(ok, err)
				if err != nil {
					log.Fatalf("wait failed: %v", err)
				}
				if code != gitfab.ExitOK {
					os.Exit(code)
				}
			case *once || *once1 || *asJSON:
				if err := gitfab.ListRuns(os.Stdout, owner, repoName, token, *branch, *asJSON); err != nil {
					log.Fatalf("list failed: %v", err)
				}
			default:
				if err := gitfab.WatchRuns(os.Stdout, owner, repoName, token, *branch, 5*time.Second); err != nil {
					log.Fatalf("watch failed: %v", err)
				}
			}

		case gitfab.PlatformGitLab:
			host, projectPath, err := gitfab.ParseGitLabProject(remoteURL)
			if err != nil {
				log.Fatalf("Failed to parse project path from remote: %v", err)
			}
			token := os.Getenv("GITLAB_TOKEN")
			switch {
			case *fail || *failF:
				if err := gitfab.ExplainPipelineFailure(os.Stdout, host, projectPath, token, *branch, *failTail); err != nil {
					log.Fatalf("fail report failed: %v", err)
				}
			case *wait:
				ok, err := gitfab.WaitPipelines(os.Stdout, host, projectPath, token, *branch, 5*time.Second, *asJSON, *allowEmpty)
				code, err := gitfab.WaitExitCode(ok, err)
				if err != nil {
					log.Fatalf("wait failed: %v", err)
				}
				if code != gitfab.ExitOK {
					os.Exit(code)
				}
			case *once || *once1 || *asJSON:
				if err := gitfab.ListPipelines(os.Stdout, host, projectPath, token, *branch, *asJSON); err != nil {
					log.Fatalf("list failed: %v", err)
				}
			default:
				if err := gitfab.WatchPipelines(os.Stdout, host, projectPath, token, *branch, 5*time.Second); err != nil {
					log.Fatalf("watch failed: %v", err)
				}
			}

		default:
			log.Fatalf("-watch/-once/-wait/-fail only support GitHub and GitLab repositories")
		}
		return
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
