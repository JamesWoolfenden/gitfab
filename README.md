# gitfab

Opens a git repository in your default browser. Similar to `hub browse` but works with any Git hosting platform (GitHub, GitLab, Bitbucket, etc.) and can be run from any subdirectory within a repository.

## Features

- 🌐 **Universal Support** - Works with GitHub, GitLab, Bitbucket, and any Git hosting service
- 📁 **Smart Repository Detection** - Finds the Git repository from any subdirectory
- 🔄 **Multiple URL Formats** - Handles SSH, HTTPS, and ssh:// protocol URLs
- 🎯 **Remote Selection** - Choose which remote to open (defaults to `origin`)
- 🚀 **Pipeline Support** - Use `--target` flag to open Actions/Pipelines page (auto-detects platform)
- 👀 **Watch CI Builds** - Use `--watch` to follow GitHub Actions runs live in your terminal
- 🤖 **Agent & Script Friendly** - Non-interactive `--once`/`--wait`/`--fail` modes, `--json` output and stable exit codes
- ⚡ **Fast & Lightweight** - Single binary with no dependencies

## Installation

### Homebrew (macOS/Linux)

```bash
brew install JamesWoolfenden/tap/gitfab
```

### From Source

```bash
go install github.com/jameswoolfenden/gitfab@latest
```

### Pre-built Binaries

Download the latest binary from the [releases page](https://github.com/JamesWoolfenden/gitfab/releases).

## Usage

### Basic Usage

Simply run `gitfab` from anywhere within a Git repository:

```bash
gitfab
```

This will open the repository's `origin` remote URL in your default browser.

### Command-Line Flags

```bash
gitfab [flags]
```

#### Flags

- `--help` - Show help information
- `--version` - Show version information
- `--remote <name>` - Specify which remote to open (default: "origin")
- `--target` or `-t` - Open pipeline/actions page (auto-detects based on platform)
- `--watch` or `-w` - Watch running CI builds in the console (GitHub only)
- `--once` or `-1` - Print CI build status once as a plain table and exit (GitHub only)
- `--wait` - Block until active CI runs finish, print result; exit 0 if all passed, 1 if a run failed, 2 if no run was watched, 3 if gitfab itself failed
- `--allow-empty` - With `--wait`, exit 0 instead of 2 when no run appeared within the grace window (a notice is still printed to stderr)
- `--json` - Emit CI build status as JSON instead of a table (with `--once` or `--wait`); with `--wait` the summary lines go to stderr so stdout stays valid JSON
- `--fail` or `-f` - Show the failing job, step and log tail of the most recent failed run (GitHub only)
- `--tail <n>` - Number of log lines to show per failed job with `--fail` (default 60)
- `--branch <name>` - Filter `--watch`/`--once`/`--wait`/`--fail` to runs on a single branch
- `--history` - With `--once`/`--wait`, list every recent run instead of only the newest run of each workflow

#### Targets

`--once`, `--wait` and `--fail` take any number of targets, so you don't need to be inside the repository and one call can cover several PRs across repositories:

| Target | Meaning |
|---|---|
| `owner/repo` | GitHub repository (`github.com/` prefix optional) |
| `owner/repo#123` | GitHub pull request 123 (its head branch) |
| `owner/repo@branch` | GitHub repository, one branch |
| `host/group/project!12` | GitLab merge request 12 (host first, e.g. `gitlab.com`) |
| `host/group/project@branch` | GitLab project, one branch |

With no targets gitfab uses the current repository's remote, as before. `--wait` on several targets waits on them concurrently and prints each target's block (headed `== target`) as it finishes.

#### Tokens

GitHub calls use `GITHUB_TOKEN`. When it is unset, or cannot read a repository (a fine-grained or SSO-unauthorised token often gets a 404 on organisation repositories), gitfab uses the `gh` CLI's own login (`gh auth token`) instead and says so on stderr. GitLab uses `GITLAB_TOKEN`.

### Examples

**Open the default remote (origin):**

```bash
gitfab
```

**Open a specific remote:**

```bash
gitfab --remote upstream
```

**Check version:**

```bash
gitfab --version
```

**Show help:**

```bash
gitfab --help
```

**Open the pipelines/actions page:**

```bash
gitfab --target
# or use the shorthand
gitfab -t
```

This will open:

- GitHub: `/actions` page
- GitLab: `/-/pipelines` page
- Bitbucket: `/pipelines` page

**Watch CI builds in the terminal:**

```bash
gitfab --watch
# or use the shorthand
gitfab -w
```

Polls GitHub Actions every 5 seconds and renders a live table of workflow runs (status, workflow, branch, event, age). Exits automatically once all in‑progress builds finish, or press `Ctrl+C` to stop.

```text
Watching JamesWoolfenden/gitfab — Ctrl+C to stop

STATUS         WORKFLOW         BRANCH        EVENT         AGE  ID
● in_progress  CI               feat/watch    push          12s  9123456789
● queued       CodeQL           feat/watch    push          12s  9123456790
✓ success      CI               main          push          3m   9123456712
✗ failure      goreleaser       v0.1.0        push          1h   9123455100
- cancelled    CI               chore/deps    pull_request  2h   9123454001

Updated 09:41:07
```

Set `GITHUB_TOKEN` to authenticate — without it you are limited to public repos and the unauthenticated GitHub API rate limit:

```bash
export GITHUB_TOKEN=ghp_xxx
gitfab -w
```

**One‑shot status (script/pipe friendly):**

```bash
gitfab --once                 # plain table, no ANSI escapes
gitfab -1 --branch feat/foo   # only runs on feat/foo
gitfab --json | jq '.[0]'     # machine‑readable
```

**Wait for CI to finish:**

```bash
git push
gitfab --wait --branch "$(git rev-parse --abbrev-ref HEAD)"
echo "exit=$?"   # 0 all passed, 1 a run failed, 2 nothing was watched, 3 gitfab error

# several PRs at once, from anywhere
gitfab --wait myorg/api#660 myorg/web#71
```

`--wait` polls until every run that was active during the wait has completed, prints a final table (or JSON with `--json`), and exits 1 if any of them failed, timed out, or was cancelled. Only the newest run of each workflow is judged: an older run superseded by a re-push (often cancelled by a `concurrency` group) does not fail the wait. Transient API errors (network errors, HTTP 5xx or 429) are retried up to 3 times in a row before it gives up with exit 3. A run created after `--wait` started is judged even if it finishes between polls; runs that had already finished before it started are ignored. If no run appears within the grace window (about 30 seconds) it prints a notice to stderr and exits 2, so a CI gate cannot pass without a pipeline having run; pass `--allow-empty` to exit 0 in that case instead. Exit codes: 0 all watched runs passed, 1 a watched run failed, 2 nothing was watched, 3 gitfab itself failed (auth, API, bad target). With several targets the exit code is the worst of them, in the order 3, 1, 2, 0.

The last line of `--wait` output is always a `RESULT:` line, so a script or agent can read the outcome without parsing the table:

```
RESULT: PASS 3/3
RESULT: FAIL 1/3: Pull request
RESULT: NONE
RESULT: ERROR <message>
RESULT: FAIL 1/2 targets: myorg/web#71 (fail)    # overall line for several targets
```

With `--json` these lines go to stderr; with several targets stdout is one JSON array of `{target, branch, result, error, data}`, where `data` is that target's runs. Handy in shell scripts or as a background task in your editor/agent.

**Explain a failure:**

```bash
gitfab --fail                       # most recent failed run, last 60 log lines
gitfab -f --branch main --tail 200  # scope to a branch, more context
gitfab -f myorg/api#660             # a PR in another repository
```

GitHub job logs are cut at the runner's `Post job cleanup.` line, so the tail ends at the failure rather than at git housekeeping.

`--fail` finds the most recent non‑success run, lists each failed job and step, and prints the tail of the job log so you can see the error without leaving the terminal.

## Using with Agents and CI

gitfab works well as a tool for AI coding agents and scripts, not just for humans at a terminal. The CI commands are non-interactive, never prompt, and keep output predictable:

- **stdout is data, stderr is diagnostics.** With `--json`, stdout is always valid JSON; notices and summaries go to stderr.
- **No ANSI escapes** in `--once` or `--json` output (`--fail` output is coloured for terminals).
- **Stable exit codes** for `--wait`: `0` all watched runs passed, `1` a run failed (or API errors persisted), `2` no run was watched.

| Goal | Command |
| --- | --- |
| Block until CI finishes and gate on the result | `gitfab --wait --json --branch "$(git rev-parse --abbrev-ref HEAD)"` |
| Snapshot current status | `gitfab --once --json` |
| Get the failing job, step and log tail | `gitfab --fail --tail 100` |

A typical agent loop: `git push`, then `gitfab --wait`, and if the exit code is `1`, `gitfab --fail` to read why it failed. Set `GITHUB_TOKEN` so the agent isn't limited by the unauthenticated API rate limit. Use `--allow-empty` if a push may legitimately trigger no workflow.

## How It Works

1. Detects the Git repository by walking up the directory tree from your current location
2. Reads the Git configuration to find the specified remote
3. Converts the Git URL to an HTTP(S) URL (handles SSH and HTTPS formats)
4. Opens the URL in your default browser

## Supported Platforms

- macOS
- Linux
- Windows

## Development

### Build

```bash
make build
```

### Run Tests

```bash
go test -v ./...
```

### Create Release

```bash
make bump
```

## License

See [LICENSE](LICENSE) file for details.

## Contributing

Contributions are welcome! Please feel free to submit a Pull Request.
