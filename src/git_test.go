package gitfab

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestFindGitRepository(t *testing.T) {
	// Create a temporary directory structure with a git repo
	tempDir := t.TempDir()

	// Create .git directory
	gitDir := filepath.Join(tempDir, ".git")
	err := os.Mkdir(gitDir, 0755)
	if err != nil {
		t.Fatalf("Failed to create .git directory: %v", err)
	}

	// Create a subdirectory
	subDir := filepath.Join(tempDir, "subdir", "nested")
	err = os.MkdirAll(subDir, 0755)
	if err != nil {
		t.Fatalf("Failed to create subdirectory: %v", err)
	}

	t.Run("Find from root", func(t *testing.T) {
		result, err := FindGitRepository(tempDir)
		if err != nil {
			t.Errorf("findGitRepository(%q) returned error: %v", tempDir, err)
		}
		if result != tempDir {
			t.Errorf("findGitRepository(%q) = %q, want %q", tempDir, result, tempDir)
		}
	})

	t.Run("Find from subdirectory", func(t *testing.T) {
		result, err := FindGitRepository(subDir)
		if err != nil {
			t.Errorf("findGitRepository(%q) returned error: %v", subDir, err)
		}
		if result != tempDir {
			t.Errorf("findGitRepository(%q) = %q, want %q", subDir, result, tempDir)
		}
	})

	t.Run("Not a git repository", func(t *testing.T) {
		nonGitDir := filepath.Join(t.TempDir(), "notgit")
		err := os.Mkdir(nonGitDir, 0755)
		if err != nil {
			t.Fatalf("Failed to create directory: %v", err)
		}

		_, err = FindGitRepository(nonGitDir)
		if err == nil {
			t.Error("findGitRepository should return error for non-git directory")
		}
	})
}

// In a linked worktree or a submodule, .git is a file ("gitdir: <path>"), not a directory.
func TestFindGitRepositoryGitFile(t *testing.T) {
	tempDir := t.TempDir()

	gitFile := filepath.Join(tempDir, ".git")
	if err := os.WriteFile(gitFile, []byte("gitdir: /elsewhere/.git/worktrees/wt\n"), 0600); err != nil {
		t.Fatalf("Failed to create .git file: %v", err)
	}

	subDir := filepath.Join(tempDir, "subdir", "nested")
	if err := os.MkdirAll(subDir, 0755); err != nil {
		t.Fatalf("Failed to create subdirectory: %v", err)
	}

	for _, start := range []string{tempDir, subDir} {
		result, err := FindGitRepository(start)
		if err != nil {
			t.Errorf("FindGitRepository(%q) returned error: %v", start, err)
		}
		if result != tempDir {
			t.Errorf("FindGitRepository(%q) = %q, want %q", start, result, tempDir)
		}
	}
}

// Against a real linked worktree created by the git CLI.
func TestFindGitRepositoryWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}

	root := t.TempDir()
	main := filepath.Join(root, "main")
	wt := filepath.Join(root, "wt")

	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	if err := os.Mkdir(main, 0755); err != nil {
		t.Fatal(err)
	}
	run(main, "init", "-q")
	run(main, "commit", "-q", "--allow-empty", "-m", "init")
	run(main, "worktree", "add", "-q", wt, "-b", "wt-branch")

	// Resolve symlinks (macOS /var -> /private/var) so the comparison is stable.
	want, err := filepath.EvalSymlinks(wt)
	if err != nil {
		t.Fatal(err)
	}

	result, err := FindGitRepository(wt)
	if err != nil {
		t.Fatalf("FindGitRepository(%q) returned error: %v", wt, err)
	}
	got, _ := filepath.EvalSymlinks(result)
	if got != want {
		t.Errorf("FindGitRepository(%q) = %q, want %q", wt, got, want)
	}
}

func TestTranslateGit2Url(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "SSH URL with git@",
			input:    "git@github.com:JamesWoolfenden/gitfab.git",
			expected: "https://github.com/JamesWoolfenden/gitfab",
		},
		{
			name:     "SSH URL without .git",
			input:    "git@github.com:user/repo",
			expected: "https://github.com/user/repo",
		},
		{
			name:     "HTTPS URL with .git",
			input:    "https://github.com/user/repo.git",
			expected: "https://github.com/user/repo",
		},
		{
			name:     "HTTPS URL without .git",
			input:    "https://github.com/user/repo",
			expected: "https://github.com/user/repo",
		},
		{
			name:     "HTTP URL with .git",
			input:    "http://example.com/user/repo.git",
			expected: "http://example.com/user/repo",
		},
		{
			name:     "SSH protocol URL with git@",
			input:    "ssh://git@github.com/user/repo.git",
			expected: "https://github.com/user/repo",
		},
		{
			name:     "SSH protocol URL without git@",
			input:    "ssh://github.com/user/repo.git",
			expected: "https://github.com/user/repo",
		},
		{
			name:     "GitLab SSH URL",
			input:    "git@gitlab.com:group/subgroup/project.git",
			expected: "https://gitlab.com/group/subgroup/project",
		},
		{
			name:     "Bitbucket SSH URL",
			input:    "git@bitbucket.org:team/repo.git",
			expected: "https://bitbucket.org/team/repo",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := TranslateGit2Url(tt.input)
			if result != tt.expected {
				t.Errorf("translateGit2Url(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}
