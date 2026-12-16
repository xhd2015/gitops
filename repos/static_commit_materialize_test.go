package repos

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A cold static cache no longer clones the default branch: it inits and fetches
// the one commit the caller asked for (measured on a monorepo: 28.4s/89MB
// clone+fetch vs 17.1s/72.5MB fetch-only). The commit must end up anchored so
// HEAD resolves and git cannot prune it.
func TestStaticBareMaterializeByCommit(t *testing.T) {
	remote, featureHead, masterHead := makeStaticCommitsTestRemote(t)
	reposRoot := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	cloneURL := "file://" + filepath.ToSlash(remote)

	cacheDir, err := EnsureStaticBareCache(context.Background(), cloneURL, BareCacheOptions{
		Depth:           1,
		ReposRoot:       reposRoot,
		Commit:          featureHead,
		AnchorRefPrefix: "refs/example/",
	})
	if err != nil {
		t.Fatalf("materialize by commit: %v", err)
	}
	if !bareCacheFullyReady(cacheDir) {
		t.Fatal("anchored bare is not fully ready (marker + HEAD)")
	}

	// HEAD resolves to the requested commit, under the caller-chosen namespace.
	if got := strings.TrimSpace(gitTestOutput(t, cacheDir, "rev-parse", "HEAD")); got != featureHead {
		t.Fatalf("HEAD = %s, want %s", got, featureHead)
	}
	wantRef := "refs/example/" + featureHead[:8]
	if got := strings.TrimSpace(gitTestOutput(t, cacheDir, "rev-parse", wantRef)); got != featureHead {
		t.Fatalf("%s = %s, want %s", wantRef, got, featureHead)
	}

	// No clone artefacts: neither branches nor remote-tracking refs were fetched.
	heads := strings.TrimSpace(gitTestOutput(t, cacheDir, "for-each-ref", "--format=%(refname)", "refs/heads/"))
	if heads != "" {
		t.Fatalf("anchored bare has branch refs (%q): a clone happened", heads)
	}
	remotes := strings.TrimSpace(gitTestOutput(t, cacheDir, "for-each-ref", "--format=%(refname)", "refs/remotes/"))
	if remotes != "" {
		t.Fatalf("anchored bare has origin refs (%q): the default branch was fetched", remotes)
	}

	// Depth-1 boundary is still recorded, so the connectivity ladder behaves as before.
	if _, err := os.Stat(filepath.Join(cacheDir, "shallow")); err != nil {
		t.Fatalf("shallow boundary missing: %v", err)
	}

	// The object set is enough to materialize a detached worktree.
	worktree := filepath.Join(t.TempDir(), "wt")
	if err := AddDetachedWorktreeContext(context.Background(), cacheDir, worktree, featureHead); err != nil {
		t.Fatalf("worktree add from anchored bare: %v", err)
	}

	// A later commit is fetched and anchored too, without touching the branch refs.
	if err := FetchCommits(context.Background(), cacheDir, []string{masterHead}, FetchCommitsOptions{
		CloneURL:        cloneURL,
		AnchorRefPrefix: "refs/example/",
	}); err != nil {
		t.Fatalf("fetch second commit: %v", err)
	}
	if got := strings.TrimSpace(gitTestOutput(t, cacheDir, "rev-parse", "refs/example/"+masterHead[:8])); got != masterHead {
		t.Fatalf("second anchor = %s, want %s", got, masterHead)
	}
}

// When the remote cannot hand over the asked commit (force-pushed away /
// unreachable), the acquire falls back to the default-branch clone instead of
// failing the whole job.
func TestStaticBareMaterializeByCommitFallsBackWhenUnobtainable(t *testing.T) {
	remote, _, _ := makeStaticCommitsTestRemote(t)
	reposRoot := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	cloneURL := "file://" + filepath.ToSlash(remote)

	bogus := strings.Repeat("0", 40)
	cacheDir, err := EnsureStaticBareCache(context.Background(), cloneURL, BareCacheOptions{
		Depth:           1,
		ReposRoot:       reposRoot,
		Commit:          bogus,
		AnchorRefPrefix: "refs/example/",
	})
	if err != nil {
		t.Fatalf("fallback after unobtainable commit must succeed: %v", err)
	}
	if !bareCacheFullyReady(cacheDir) {
		t.Fatal("fallback bare is not fully ready")
	}
	// Fallback is the clone path: it leaves the default branch checked out as a
	// local ref (an anchored by-commit bare has none), and no anchor.
	if heads := strings.TrimSpace(gitTestOutput(t, cacheDir, "for-each-ref", "--format=%(refname)", "refs/heads/")); heads == "" {
		t.Fatal("fallback did not clone the default branch (no branch refs)")
	}
	if anchors := strings.TrimSpace(gitTestOutput(t, cacheDir, "for-each-ref", "--format=%(refname)", "refs/example/")); anchors != "" {
		t.Fatalf("fallback bare has anchor refs: %q", anchors)
	}
}

// A killed `git fetch --depth=1` leaves shallow.lock and every later fetch of
// that bare then fails with "Unable to create '.../shallow.lock': File exists".
// Removing it is only safe inside the repo flock (all writers take it), and the
// mtime gate keeps a concurrent non-flock command's lock alive.
func TestRemoveStaleGitLocks(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-5 * time.Minute)

	write := func(rel string, mtime time.Time) string {
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("lock"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		return path
	}

	staleShallow := write("shallow.lock", old)
	staleRef := write("refs/heads/main.lock", old)
	freshIndex := write("index.lock", time.Now())
	unrelated := write("notes.txt", old)

	removed := RemoveStaleGitLocks(dir)
	got := map[string]bool{}
	for _, p := range removed {
		got[filepath.Base(p)] = true
	}
	if len(removed) != 2 || !got["shallow.lock"] || !got["main.lock"] {
		t.Fatalf("removed = %v, want shallow.lock and refs/heads/main.lock", removed)
	}
	for _, gone := range []string{staleShallow, staleRef} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("%s still exists", gone)
		}
	}
	for _, kept := range []string{freshIndex, unrelated} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("%s must be kept: %v", kept, err)
		}
	}
}

// End to end: a stale shallow.lock in the bare no longer wedges the next fetch.
func TestFetchCommitsClearsStaleShallowLock(t *testing.T) {
	remote, featureHead, masterHead := makeStaticCommitsTestRemote(t)
	reposRoot := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	cloneURL := "file://" + filepath.ToSlash(remote)

	cacheDir, err := EnsureStaticBareCache(context.Background(), cloneURL, BareCacheOptions{
		Depth:           1,
		ReposRoot:       reposRoot,
		Commit:          featureHead,
		AnchorRefPrefix: "refs/example/",
	})
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}

	lock := filepath.Join(cacheDir, "shallow.lock")
	if err := os.WriteFile(lock, []byte("guard"), 0o644); err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(-5 * time.Minute)
	if err := os.Chtimes(lock, stale, stale); err != nil {
		t.Fatal(err)
	}

	if err := FetchCommits(context.Background(), cacheDir, []string{masterHead}, FetchCommitsOptions{
		CloneURL:        cloneURL,
		AnchorRefPrefix: "refs/example/",
	}); err != nil {
		t.Fatalf("fetch after stale shallow.lock must succeed: %v", err)
	}
	if _, err := os.Stat(lock); !os.IsNotExist(err) {
		t.Fatal("stale shallow.lock was not removed")
	}
}

// A worktree registration whose directory is gone must not block a new add.
func TestAddDetachedWorktreePrunesStaleRegistration(t *testing.T) {
	remote, featureHead, _ := makeStaticCommitsTestRemote(t)
	reposRoot := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	cloneURL := "file://" + filepath.ToSlash(remote)

	cacheDir, err := EnsureStaticBareCache(context.Background(), cloneURL, BareCacheOptions{
		Depth:           1,
		ReposRoot:       reposRoot,
		Commit:          featureHead,
		AnchorRefPrefix: "refs/example/",
	})
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}

	gone := filepath.Join(t.TempDir(), "gone")
	if err := AddDetachedWorktreeContext(context.Background(), cacheDir, gone, featureHead); err != nil {
		t.Fatalf("first worktree: %v", err)
	}
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}

	fresh := filepath.Join(t.TempDir(), "fresh")
	if err := AddDetachedWorktreeContext(context.Background(), cacheDir, fresh, featureHead); err != nil {
		t.Fatalf("worktree add after a deleted registration: %v", err)
	}
	if _, err := os.Stat(filepath.Join(fresh, ".git")); err != nil {
		t.Fatalf("fresh worktree missing: %v", err)
	}
}
