package git

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/xhd2015/gitops/model"
)

// These tests call the public operation against local repositories, not only
// the argv runner: Git itself can execute programs through injected options.
func TestGrepLinesRejectsOptionAndControlRefs(t *testing.T) {
	t.Parallel()
	dir, _ := grepTestRepo(t)
	marker := filepath.Join(dir, "GREP_OPTION_MARKER")
	refs := []string{
		"", "-", "--", "--help", "--no-index", "--cached",
		"--open-files-in-pager=touch " + marker,
		"HEAD\x00", "HEAD\n", "HEAD\r", "HEAD\t", "HEAD\x7f",
	}
	for _, ref := range refs {
		t.Run(ref, func(t *testing.T) {
			_, err := GrepLines(dir, ref, &model.GrepLineOptions{Patterns: []string{"hello"}})
			if err == nil {
				t.Fatalf("expected rejection of ref %q", ref)
			}
			if ref != "" && !strings.Contains(err.Error(), "invalid grep ref") {
				t.Fatalf("ref must be rejected before invoking Git: %v", err)
			}
		})
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("option injection executed a program: %v", err)
	}
}

func TestGrepLinesResolvesCommitRevisions(t *testing.T) {
	t.Parallel()
	dir, head := grepTestRepo(t)
	run(t, dir, "git", "branch", "feature/grep", head)
	run(t, dir, "git", "update-ref", "refs/remotes/origin/feature/grep", head)
	run(t, dir, "git", "tag", "grep-light", head)
	run(t, dir, "git", "tag", "-a", "grep-annotated", "-m", "annotated", head)
	refs := []string{"HEAD", "feature/grep", "origin/feature/grep", "grep-light", "grep-annotated", head, head[:10], "HEAD~0", "HEAD^0"}
	for _, ref := range refs {
		t.Run(ref, func(t *testing.T) {
			assertGrepLines(t, dir, ref, &model.GrepLineOptions{Patterns: []string{"hello"}, Files: []string{"a.txt"}}, map[string][]int{"a.txt": {1}})
		})
	}
	assertGrepLines(t, dir, "HEAD~1", &model.GrepLineOptions{Patterns: []string{"hello"}}, map[string][]int{})
}

func TestGrepLinesExistingSpecialRefsDoNotExecuteShell(t *testing.T) {
	t.Parallel()
	dir, head := grepTestRepo(t)
	// All are real Git refs. They must continue to work without ever reaching
	// a shell, rather than being safe only because rev-parse fails first.
	refs := []string{
		"special;touch${IFS}GREP_SHELL_MARKER",
		"special|touch${IFS}GREP_SHELL_MARKER",
		"special`touch${IFS}GREP_SHELL_MARKER`",
		"special$(touch${IFS}GREP_SHELL_MARKER)",
	}
	for _, ref := range refs {
		run(t, dir, "git", "update-ref", "refs/heads/"+ref, head)
		assertGrepLines(t, dir, ref, &model.GrepLineOptions{Patterns: []string{"hello"}, Files: []string{"a.txt"}}, map[string][]int{"a.txt": {1}})
	}
	if _, err := os.Stat(filepath.Join(dir, "GREP_SHELL_MARKER")); !os.IsNotExist(err) {
		t.Fatalf("shell metacharacters were executed: %v", err)
	}
}

func TestGrepLinesPreservesSearchOptions(t *testing.T) {
	t.Parallel()
	dir, _ := grepTestRepo(t)
	cases := []struct {
		name string
		opts model.GrepLineOptions
		want map[string][]int
	}{
		{"no_match", model.GrepLineOptions{Patterns: []string{"not-present"}}, map[string][]int{}},
		{"case_sensitive", model.GrepLineOptions{Patterns: []string{"Hello"}}, map[string][]int{"a.txt": {2}, "b.go": {1}}},
		{"ignore_case", model.GrepLineOptions{IgnoreCase: true, Patterns: []string{"HELLO"}}, map[string][]int{"--help": {1}, "a.txt": {1, 2}, "b.go": {1}}},
		{"regex", model.GrepLineOptions{Posix: true, Patterns: []string{"h(ello|i)"}, Files: []string{"a.txt"}}, map[string][]int{"a.txt": {1, 3}}},
		{"word", model.GrepLineOptions{WordMatch: true, Patterns: []string{"word"}}, map[string][]int{"a.txt": {4}}},
		{"patterns", model.GrepLineOptions{Patterns: []string{"", "hello", "word"}, Files: []string{"a.txt"}}, map[string][]int{"a.txt": {1, 4, 5}}},
		{"option_like_pattern", model.GrepLineOptions{Patterns: []string{"--help"}}, map[string][]int{"a.txt": {6}}},
		{"path_glob", model.GrepLineOptions{IgnoreCase: true, Patterns: []string{"hello"}, Files: []string{"*.go"}}, map[string][]int{"b.go": {1}}},
		{"option_like_path", model.GrepLineOptions{Patterns: []string{"hello"}, Files: []string{"--help"}}, map[string][]int{"--help": {1}}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			assertGrepLines(t, dir, "HEAD", &tt.opts, tt.want)
		})
	}
}

func TestGrepLinesReportsErrors(t *testing.T) {
	t.Parallel()
	dir, _ := grepTestRepo(t)
	tree, err := RunGit(dir, "rev-parse", "HEAD^{tree}")
	if err != nil {
		t.Fatal(err)
	}
	blob, err := RunGit(dir, "rev-parse", "HEAD:a.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"missing-ref", tree, blob, "HEAD:a.txt", "HEAD~1..HEAD"} {
		if _, err := GrepLines(dir, ref, &model.GrepLineOptions{Patterns: []string{"hello"}}); err == nil {
			t.Errorf("expected invalid/non-commit revision %q to fail", ref)
		}
	}
	for _, opts := range []*model.GrepLineOptions{nil, {}, {Patterns: []string{"", ""}}, {Patterns: []string{"["}}} {
		if _, err := GrepLines(dir, "HEAD", opts); err == nil {
			t.Errorf("expected invalid patterns %+v to fail", opts)
		}
	}
}

func TestGrepLinesWorkingTree(t *testing.T) {
	t.Parallel()
	dir, _ := grepTestRepo(t)
	mustWrite(t, filepath.Join(dir, "a.txt"), "not-in-commit\nworking-only\n")
	assertGrepLines(t, dir, COMMIT_WORKING, &model.GrepLineOptions{Patterns: []string{"working-only"}}, map[string][]int{"a.txt": {2}})
	assertGrepLines(t, dir, "HEAD", &model.GrepLineOptions{Patterns: []string{"working-only"}}, map[string][]int{})
}

func TestGrepLinesBareRepository(t *testing.T) {
	t.Parallel()
	dir, head := grepTestRepo(t)
	bare := filepath.Join(t.TempDir(), "repo.git")
	run(t, dir, "git", "clone", "--bare", dir, bare)
	assertGrepLines(t, bare, head, &model.GrepLineOptions{Patterns: []string{"hello"}, Files: []string{"a.txt"}}, map[string][]int{"a.txt": {1}})
	if _, err := GrepLines(bare, COMMIT_WORKING, &model.GrepLineOptions{Patterns: []string{"hello"}}); err == nil {
		t.Fatal("WORKING in a bare repo must report a Git error, not empty success")
	}
}

func TestGrepLinesSHA256Repository(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if _, err := RunGit(dir, "init", "--object-format=sha256"); err != nil {
		if strings.Contains(err.Error(), "unknown option") || strings.Contains(err.Error(), "unknown hash algorithm") {
			t.Skipf("Git does not support SHA-256 repositories: %v", err)
		}
		t.Fatal(err)
	}
	run(t, dir, "git", "config", "user.name", "Grep Test")
	run(t, dir, "git", "config", "user.email", "grep@example.com")
	run(t, dir, "git", "config", "core.hooksPath", "/dev/null")
	mustWrite(t, filepath.Join(dir, "a.txt"), "hello\n")
	run(t, dir, "git", "add", "a.txt")
	run(t, dir, "git", "commit", "--no-verify", "-m", "sha256 fixture")
	commit, err := resolveGrepCommit(dir, "HEAD")
	if err != nil || len(commit) != 64 {
		t.Fatalf("SHA-256 resolution = %q, %v", commit, err)
	}
	assertGrepLines(t, dir, "HEAD", &model.GrepLineOptions{Patterns: []string{"hello"}}, map[string][]int{"a.txt": {1}})
}

func grepTestRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	initGitRepo(t, dir)
	mustWrite(t, filepath.Join(dir, "a.txt"), "hello\nHello\nhi\nword\nwords\n--help\n")
	mustWrite(t, filepath.Join(dir, "b.go"), "Hello\n")
	mustWrite(t, filepath.Join(dir, "--help"), "hello\n")
	run(t, dir, "git", "add", "--", "a.txt", "b.go", "--help")
	run(t, dir, "git", "commit", "--no-verify", "-m", "grep fixture")
	head, err := RunGit(dir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return dir, head
}

func assertGrepLines(t *testing.T, dir, ref string, opts *model.GrepLineOptions, want map[string][]int) {
	t.Helper()
	got, err := GrepLines(dir, ref, opts)
	if err != nil {
		t.Fatalf("GrepLines(%q): %v", ref, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("GrepLines(%q) = %#v, want %#v", ref, got, want)
	}
}
