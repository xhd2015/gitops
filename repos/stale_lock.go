package repos

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// staleGitLockMinAge is how old a lock file must be before it is treated as
// left behind by a killed git command. A live git writes the lock and removes
// it within seconds; 60s keeps a concurrent command (one that does not take the
// repo flock, e.g. `git worktree add`) safe from deletion.
const staleGitLockMinAge = 60 * time.Second

// staleGitLockNames are the lock files a killed git command can leave at the
// root of a bare repository. refs/**/*.lock is scanned separately.
var staleGitLockNames = []string{"shallow.lock", "index.lock", "packed-refs.lock", "config.lock", "HEAD.lock"}

// RemoveStaleGitLocks removes git lock files a killed git process left in a
// bare cache, and returns the paths it removed.
//
// Measured failure it repairs (worker, 24h): a `git fetch --depth=1` killed by
// its timeout leaves `shallow.lock` behind and every later fetch of that repo
// fails with "fatal: Unable to create '.../shallow.lock': File exists ...
// remove the file manually to continue.", which strands the cache until someone
// edits the pod by hand.
//
// Call ONLY while holding the repo flock (acquireRepoLockContext): every writer
// of this bare goes through the flock, so a lock found there inside the
// critical section belongs to a process that is gone. Do not call it outside
// the lock — a live git may own the file.
func RemoveStaleGitLocks(cacheDir string) []string {
	removed := make([]string, 0, 1)
	cutoff := time.Now().Add(-staleGitLockMinAge)

	consider := func(path string) {
		info, err := os.Stat(path)
		if err != nil || info.IsDir() {
			return
		}
		if info.ModTime().After(cutoff) {
			return
		}
		if err := os.Remove(path); err == nil {
			removed = append(removed, path)
		}
	}

	for _, name := range staleGitLockNames {
		consider(filepath.Join(cacheDir, name))
	}
	_ = filepath.WalkDir(filepath.Join(cacheDir, "refs"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".lock") {
			consider(path)
		}
		return nil
	})
	return removed
}
