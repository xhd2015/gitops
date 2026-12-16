package repos

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// EnsureStaticBareCache creates or reuses a shallow tip-only bare under
// {ReposRoot}/static-cache/<url-segments>/. Unlike EnsureBareCache with Depth>0
// (meta-only placeholder), this always materializes a real shallow bare so tip
// refs resolve. file:// remotes use --no-local so objects are not hardlinked
// from the full local history.
//
// Corrupt-bare recovery reuses the same holder-gated wipe logic as full cache:
// when BareHoldCount > 0, wipe is refused.
func EnsureStaticBareCache(ctx context.Context, cloneURL string, opts BareCacheOptions) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	cacheDir, err := StaticCacheDirUnder(opts.ReposRoot, cloneURL)
	if err != nil {
		return "", err
	}

	auth, gitURL, err := mergeAuth(opts.Auth, cloneURL)
	if err != nil {
		return "", fmt.Errorf("parse auth: %w", err)
	}
	gitURL = cloneURLForGit(gitURL, auth)

	if opts.Commit != "" && strings.TrimSpace(opts.AnchorRefPrefix) == "" {
		return "", fmt.Errorf("static bare by commit requires AnchorRefPrefix")
	}

	if _, statErr := os.Stat(cacheDir); statErr == nil {
		if bareCacheFullyReady(cacheDir) {
			isBare, err := isBareRepository(cacheDir)
			if err != nil {
				return "", err
			}
			if !isBare {
				return "", fmt.Errorf("static cache path exists but is not a bare repository: %s", cacheDir)
			}
			opts.Trace.setMode("reuse")
			return cacheDir, nil
		}
		return finishStaticBareCacheReady(ctx, cacheDir, gitURL, auth, opts)
	} else if !os.IsNotExist(statErr) {
		return "", statErr
	}

	return materializeStaticBareCache(ctx, cacheDir, gitURL, auth, opts)
}

func finishStaticBareCacheReady(ctx context.Context, cacheDir, gitURL string, auth *GitAuthConfig, opts BareCacheOptions) (string, error) {
	lock, err := acquireRepoLockContext(ctx, cacheDir)
	if err != nil {
		return "", err
	}
	defer releaseRepoLock(lock)

	if err := ensureStaticBareCachePreparedLocked(ctx, cacheDir, gitURL, auth, opts); err != nil {
		return "", err
	}
	return cacheDir, nil
}

// ensureStaticBareCachePreparedLocked mirrors ensureBareCachePreparedLocked's
// holder-gated wipe, but materializes a shallow tip bare (no full-history fetch).
func ensureStaticBareCachePreparedLocked(ctx context.Context, cacheDir, gitURL string, auth *GitAuthConfig, opts BareCacheOptions) error {
	if bareCacheFullyReady(cacheDir) {
		return nil
	}
	if bareCacheReadyMarkerPresent(cacheDir) {
		clearBareCacheReadyMarker(cacheDir)
	}

	if _, statErr := os.Stat(cacheDir); statErr == nil {
		isBare, err := isBareRepository(cacheDir)
		if err != nil {
			// Corrupt / incomplete git dir: re-clone only when no live holders.
			if n := BareHoldCount(cacheDir); n > 0 {
				return fmt.Errorf("bare cache in use (%d holders); refuse wipe: %w", n, err)
			}
			if rmErr := os.RemoveAll(cacheDir); rmErr != nil {
				return fmt.Errorf("remove corrupt static bare cache: %w", rmErr)
			}
			return materializeStaticBareCacheLocked(ctx, cacheDir, gitURL, auth, opts)
		}
		if !isBare {
			return fmt.Errorf("static cache path exists but is not a bare repository: %s", cacheDir)
		}
		if opts.Commit != "" {
			// An anchored cache is finished by fetching its commit, never by
			// prepareStaticBareAfterClone: that would fetch origin's refs, i.e.
			// the default-branch tip this mode exists to avoid.
			if err := materializeStaticBareByCommitLocked(ctx, cacheDir, gitURL, auth, opts); err == nil {
				opts.Trace.setMode("commit")
				return nil
			} else if !commitUnobtainable(err) {
				return err
			}
			opts.Trace.setMode("clone")
			return prepareStaticBareAfterClone(ctx, cacheDir, auth, opts.Env)
		}
		// Incomplete bare: finish shallow prepare and write marker (no full fetch).
		return prepareStaticBareAfterClone(ctx, cacheDir, auth, opts.Env)
	} else if !os.IsNotExist(statErr) {
		return statErr
	}

	return materializeStaticBareCacheLocked(ctx, cacheDir, gitURL, auth, opts)
}

func materializeStaticBareCache(ctx context.Context, cacheDir, gitURL string, auth *GitAuthConfig, opts BareCacheOptions) (string, error) {
	lock, err := acquireRepoLockContext(ctx, cacheDir)
	if err != nil {
		return "", err
	}
	defer releaseRepoLock(lock)

	if opts.Commit != "" {
		err := materializeStaticBareByCommitLocked(ctx, cacheDir, gitURL, auth, opts)
		if err == nil {
			opts.Trace.setMode("commit")
			return cacheDir, nil
		}
		if !commitUnobtainable(err) {
			return "", err
		}
		// The remote cannot hand us this commit (force-pushed away / never
		// advertised). Fall back to the legacy default-branch clone, the path
		// every cold cache used before this mode existed.
		if rmErr := os.RemoveAll(cacheDir); rmErr != nil {
			return "", fmt.Errorf("remove partial static bare before clone fallback: %w", rmErr)
		}
	}

	if err := materializeStaticBareCacheLocked(ctx, cacheDir, gitURL, auth, opts); err != nil {
		return "", err
	}
	opts.Trace.setMode("clone")
	return cacheDir, nil
}

// materializeStaticBareByCommitLocked materializes a shallow static bare from
// one commit: `git init --bare` + `git fetch --depth=1 <url> <commit>`, then
// anchors the commit under AnchorRefPrefix so HEAD resolves and the objects stay
// referenced (see BareCacheOptions.Commit). Caller holds the repo flock.
func materializeStaticBareByCommitLocked(ctx context.Context, cacheDir, gitURL string, auth *GitAuthConfig, opts BareCacheOptions) error {
	if removed := RemoveStaleGitLocks(cacheDir); len(removed) > 0 && opts.Trace != nil {
		opts.Trace.StaleLocks = append(opts.Trace.StaleLocks, removed...)
	}

	if _, statErr := os.Stat(cacheDir); statErr == nil {
		if isBare, err := isBareRepository(cacheDir); err != nil || !isBare {
			if n := BareHoldCount(cacheDir); n > 0 {
				return fmt.Errorf("static cache in use (%d holders); refuse wipe: %s", n, cacheDir)
			}
			if rmErr := os.RemoveAll(cacheDir); rmErr != nil {
				return fmt.Errorf("remove unusable static bare cache: %w", rmErr)
			}
		}
	} else if !os.IsNotExist(statErr) {
		return statErr
	}

	if _, err := os.Stat(cacheDir); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(cacheDir), 0o755); err != nil {
			return fmt.Errorf("create static cache parent: %w", err)
		}
		if err := runGitWithEnvContext(ctx, "", nil, opts.Env, "init", "--bare", cacheDir); err != nil {
			return fmt.Errorf("init static bare: %w", err)
		}
	}
	if err := setBareCacheOriginURL(cacheDir, gitURL); err != nil {
		return err
	}
	if err := setBareCacheOriginFetchConfig(cacheDir); err != nil {
		return err
	}
	// Fetch through the same auth path the clone uses: cloneURLForGit strips the
	// token into auth (extraHeader), and FetchFromURL only understands
	// credentials carried in the URL.
	if err := runGitWithEnvContext(ctx, cacheDir, auth, opts.Env,
		"fetch", "--depth=1", gitURL, opts.Commit); err != nil {
		return fmt.Errorf("fetch commit %s: %s", opts.Commit, auth.maskError(err))
	}
	if err := anchorFetchedCommits(cacheDir, []string{opts.Commit}, opts.AnchorRefPrefix); err != nil {
		return err
	}
	if !bareCacheHEADResolves(cacheDir) {
		return fmt.Errorf("static bare HEAD does not resolve after fetching %s", opts.Commit)
	}
	return writeBareCacheReadyMarker(cacheDir)
}

// commitUnobtainable reports whether the remote refused to hand over the asked
// commit (force-pushed away, unreachable, filtering refused). Only then is the
// default-branch clone a useful fallback; a timeout or auth failure is not.
func commitUnobtainable(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "couldn't find remote ref") ||
		strings.Contains(s, "not our ref") ||
		strings.Contains(s, "unadvertised object") ||
		strings.Contains(s, "no such remote ref")
}

func materializeStaticBareCacheLocked(ctx context.Context, cacheDir, gitURL string, auth *GitAuthConfig, opts BareCacheOptions) error {
	if bareCacheFullyReady(cacheDir) {
		return nil
	}
	if bareCacheReadyMarkerPresent(cacheDir) {
		clearBareCacheReadyMarker(cacheDir)
	}

	if _, statErr := os.Stat(cacheDir); statErr == nil {
		isBare, err := isBareRepository(cacheDir)
		if err != nil {
			return err
		}
		if isBare {
			return prepareStaticBareAfterClone(ctx, cacheDir, auth, opts.Env)
		}
		return fmt.Errorf("static cache path exists but is not a bare repository: %s", cacheDir)
	}

	if err := cloneStaticBareCache(ctx, cacheDir, gitURL, auth, opts); err != nil {
		return err
	}
	return nil
}

// cloneStaticBareCache performs a tip-only bare clone.
// --no-local forces file:// remotes to transfer objects instead of hardlinking
// the full local object store (critical for shallow size guarantees).
func cloneStaticBareCache(ctx context.Context, cacheDir, gitURL string, auth *GitAuthConfig, opts BareCacheOptions) error {
	depth := opts.Depth
	if depth <= 0 {
		depth = 1
	}
	base := []string{"clone", "--bare", "--no-local", fmt.Sprintf("--depth=%d", depth)}

	var lastErr error
	for _, branch := range []string{"main", "master"} {
		args := append(append([]string{}, base...), "--branch", branch, gitURL, cacheDir)
		if err := runGitWithEnvContext(ctx, "", auth, opts.Env, args...); err == nil {
			return prepareStaticBareAfterClone(ctx, cacheDir, auth, opts.Env)
		} else {
			lastErr = err
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Best-effort cleanup of partial clone dir before retry.
			_ = os.RemoveAll(cacheDir)
		}
	}
	args := append(append([]string{}, base...), gitURL, cacheDir)
	err := runGitWithEnvContext(ctx, "", auth, opts.Env, args...)
	if err == nil {
		return prepareStaticBareAfterClone(ctx, cacheDir, auth, opts.Env)
	}
	if lastErr != nil {
		return fmt.Errorf("clone static bare cache: %s", auth.maskError(lastErr))
	}
	return fmt.Errorf("clone static bare cache: %s", auth.maskError(err))
}

// prepareStaticBareAfterClone configures origin fetch refspec and ensures HEAD
// resolves without performing a full-history fetch (which would defeat shallow).
func prepareStaticBareAfterClone(ctx context.Context, cacheDir string, auth *GitAuthConfig, env map[string]string) error {
	_ = auth
	_ = env
	if err := setBareCacheOriginFetchConfig(cacheDir); err != nil {
		return err
	}
	// Prefer fixing HEAD from already-cloned tip refs; avoid full fetch.
	if err := ensureBareCacheHEAD(cacheDir); err != nil {
		// Fallback: shallow re-fetch default tips only (still depth-bounded).
		if fetchErr := shallowFetchOriginTips(ctx, cacheDir, auth, env); fetchErr != nil {
			return err
		}
		if err2 := ensureBareCacheHEAD(cacheDir); err2 != nil {
			return err2
		}
	}
	return writeBareCacheReadyMarker(cacheDir)
}

func shallowFetchOriginTips(ctx context.Context, cacheDir string, auth *GitAuthConfig, env map[string]string) error {
	for _, args := range [][]string{
		{"fetch", "--depth=1", "--prune", "origin", bareCacheOriginFetch},
		{"fetch", "--depth=1", "--prune", "origin"},
	} {
		if err := runGitWithEnvContext(ctx, cacheDir, auth, env, args...); err == nil {
			return nil
		} else if !strings.Contains(err.Error(), "couldn't find remote ref") {
			return fmt.Errorf("shallow fetch static bare origin tips: %w", err)
		}
	}
	return nil
}
