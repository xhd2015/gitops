package repos

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// EnsureStaticBareCommitsOptions configures EnsureStaticBareCommits.
type EnsureStaticBareCommitsOptions struct {
	// CloneURL is required: used as the git remote argument for FetchFromURL.
	CloneURL string
	Env      map[string]string

	// Primary is required when EnsureConnected is true (connectivity pivot).
	Primary string
	// EnsureConnected ensures Primary shares a merge-base with ConnectTo
	// commits (or every other commitIDs entry when ConnectTo is empty). If the
	// static bare is still shallow and not yet connected, EnsureStaticBareCommits
	// unshallows once under the repo flock.
	EnsureConnected bool
	// ConnectTo limits which commitIDs must share history with Primary when
	// EnsureConnected is true. Other commitIDs are still fetched for presence.
	// Empty means all commitIDs except Primary.
	ConnectTo []string

	// AnchorRefPrefix keeps each fetched commit referenced under that namespace
	// (see BareCacheOptions.AnchorRefPrefix). Empty preserves legacy behaviour.
	AnchorRefPrefix string
}

// EnsureStaticBareCommitsResult reports how the bare was filled.
type EnsureStaticBareCommitsResult struct {
	// Phase is fetch_commits | unshallow | connected.
	Phase string
	// LockWait is time spent blocked on the exclusive repo flock before critical section.
	LockWait time.Duration
	// StaleLocks lists git lock files a killed git left in the bare that this
	// call removed before fetching (see RemoveStaleGitLocks).
	StaleLocks []string
}

// EnsureStaticBareCommits holds the exclusive repo flock once and:
//  1. fetches any missing commit SHAs (depth-1 FetchFromURL; tip blobs included),
//  2. when EnsureConnected and histories are not yet linked, unshallows once
//     with full objects (NoBlobFilter) so merge-base and later worktree/cat-file
//     stay local — not a blob:none promisor bare that still dials the remote,
//  3. when history is already linked but a prior blob:none unshallow left
//     missing objects, backfills those tips without a blob filter.
//
// Unshallow-once replaces the old multi-step deepen ladder (16→32→…→unshallow).
// Peers wait on this flock for the holder's network work; later waiters usually
// see connected (+ local blobs) immediately.
//
// Callers that only need missing SHAs may use FetchCommits; prefer this helper
// when EnsureConnected is needed so unshallow never races other fetches on the bare.
//
// FetchFromURL remains an unlocked primitive; this function is the safe multi-step
// entry for shared static-cache bares.
func EnsureStaticBareCommits(ctx context.Context, cacheDir string, commitIDs []string, opts EnsureStaticBareCommitsOptions) (EnsureStaticBareCommitsResult, error) {
	var result EnsureStaticBareCommitsResult
	result.Phase = "fetch_commits"

	if strings.TrimSpace(opts.CloneURL) == "" {
		return result, fmt.Errorf("EnsureStaticBareCommits: CloneURL is required")
	}
	primary := strings.TrimSpace(opts.Primary)
	if opts.EnsureConnected && primary == "" {
		return result, fmt.Errorf("EnsureStaticBareCommits: Primary is required when EnsureConnected")
	}

	lock, lockWait, err := acquireRepoLockContextTimed(ctx, cacheDir)
	result.LockWait = lockWait
	if err != nil {
		return result, err
	}
	defer releaseRepoLock(lock)

	result.StaleLocks = RemoveStaleGitLocks(cacheDir)

	if err := fetchCommitsLocked(ctx, cacheDir, commitIDs, FetchCommitsOptions{
		CloneURL:        opts.CloneURL,
		Env:             opts.Env,
		AnchorRefPrefix: opts.AnchorRefPrefix,
	}); err != nil {
		return result, err
	}

	if !opts.EnsureConnected {
		return result, nil
	}

	others := connectivityOthers(primary, commitIDs, opts.ConnectTo)
	if len(others) == 0 {
		result.Phase = "connected"
		backfillMissingBlobs(ctx, cacheDir, opts.CloneURL, []string{primary}, opts.Env, &result)
		return result, nil
	}

	ok, err := allHistoryConnected(ctx, cacheDir, primary, others)
	if err != nil {
		return result, err
	}
	if ok {
		result.Phase = "connected"
		tips := append([]string{primary}, others...)
		backfillMissingBlobs(ctx, cacheDir, opts.CloneURL, tips, opts.Env, &result)
		return result, nil
	}

	if ctx.Err() != nil {
		result.Phase = "unshallow"
		return result, ctx.Err()
	}

	// One-shot full history + blobs under the flock (NoBlobFilter).
	// A peer that unshallowed while we waited is handled by the re-check below.
	result.Phase = "unshallow"
	// Keep the unshallow error instead of discarding it. When the fetch fails
	// (network, auth, quota, disk) the connectivity re-check below also fails,
	// and reporting only "histories not connected after unshallow" hides the
	// actual cause - which is exactly what stalled this diagnosis. A partial
	// unshallow can still leave history connected, so a fetch error is not fatal
	// by itself: it is surfaced only when connectivity still fails.
	unshallowErr := FetchFromURL(ctx, cacheDir, opts.CloneURL, URLFetchOptions{
		Unshallow:    true,
		NoBlobFilter: true,
		Env:          opts.Env,
	})
	ok, err = allHistoryConnected(ctx, cacheDir, primary, others)
	if err != nil {
		return result, err
	}
	if ok {
		tips := append([]string{primary}, others...)
		backfillMissingBlobs(ctx, cacheDir, opts.CloneURL, tips, opts.Env, &result)
		return result, nil
	}
	if unshallowErr != nil {
		return result, fmt.Errorf("EnsureStaticBareCommits: histories not connected after unshallow (primary=%s others=%v), unshallow failed: %w", primary, others, unshallowErr)
	}
	// Unshallow is a no-op when the repository is already full (buildURLFetchArgs
	// returns nil for a non-shallow repo), yet the connecting history can still be
	// absent: only tips were ever fetched, so a bare that is "full" for one branch
	// may not contain the merge base with another. Grow the history explicitly
	// before giving up, otherwise the same repository fails forever - this is what
	// stranded app 62 (txn/service) across 135 report versions.
	//
	// Deepen works on a full repository too, unlike Unshallow, and each step is
	// bounded so a genuinely unrelated commit still terminates.
	result.Phase = "deepen"
	tips := append([]string{primary}, others...)
	var deepenErr error
	// Per-step trace. A deepen that "succeeds" yet leaves history unconnected is
	// indistinguishable from a failed one in the final message, and the worker
	// logs are not reachable from where these failures are triaged, so the whole
	// trace is carried into the error instead of being logged and lost.
	var trace []string
	// Start small and grow. A single large --deepen against a big repository
	// transfers enough history that the connection is routinely cut
	// ("fatal: early EOF"), so the first step must be one that succeeds:
	// measured on txn/service, deepen=50 already connects the two tips
	// (1645 commits) while deepen=500 dies with early EOF. Growing in bounded
	// steps also keeps a genuinely unrelated commit terminating.
	for _, step := range []int{50, 200, 1000, 5000, 25000} {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		// A bare `git fetch --deepen=N <url>` with no refspec only grows the
		// history of refs the remote already advertises. It never pulls in a
		// commit that no branch tip points at any more - which is exactly the
		// case here, since these tips were fetched by SHA. Passing them as the
		// refspec is what makes the deepen reach them; without it the loop ran
		// all three steps, learned nothing, and reported "not connected" even
		// though the fetch itself had succeeded.
		// A cut connection ("early EOF") is transient, not a statement about the
		// repository, so retry the same step before growing. Without this the
		// whole loop can be spent on one flaky transfer and the report fails
		// even though the history was only a fetch away.
		for attempt := 0; attempt < 2; attempt++ {
			deepenErr = FetchFromURL(ctx, cacheDir, opts.CloneURL, URLFetchOptions{
				Refs:         tips,
				Deepen:       step,
				NoBlobFilter: true,
				Env:          opts.Env,
			})
			if deepenErr == nil {
				break
			}
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
		}
		ok, err = allHistoryConnected(ctx, cacheDir, primary, others)
		if err != nil {
			return result, err
		}
		trace = append(trace, fmt.Sprintf("deepen=%d fetchErr=%v connected=%v", step, deepenErr, ok))
		if ok {
			backfillMissingBlobs(ctx, cacheDir, opts.CloneURL, tips, opts.Env, &result)
			return result, nil
		}
	}
	// The deepen error used to be discarded, which is how a failed fetch looked
	// identical to a genuinely unrelated commit. Report it when history is still
	// not connected.
	if deepenErr != nil {
		return result, fmt.Errorf("EnsureStaticBareCommits: histories not connected after deepen (primary=%s others=%v steps=[%s]), deepen failed: %w", primary, others, strings.Join(trace, "; "), deepenErr)
	}
	return result, fmt.Errorf("EnsureStaticBareCommits: histories not connected after unshallow (primary=%s others=%v unshallowErr=%v steps=[%s])", primary, others, unshallowErr, strings.Join(trace, "; "))
}

// backfillMissingBlobs fetches tip SHAs without blob:none when the bare still
// has missing objects (typical after an older blob:none unshallow). No-ops when
// everything is already local. May set result.Phase to backfill_blobs.
func backfillMissingBlobs(ctx context.Context, cacheDir, cloneURL string, tips []string, env map[string]string, result *EnsureStaticBareCommitsResult) {
	if cloneURL == "" || result == nil || ctx.Err() != nil {
		return
	}
	refs := make([]string, 0, len(tips))
	seen := map[string]bool{}
	for _, t := range tips {
		t = strings.TrimSpace(t)
		if t == "" || seen[t] {
			continue
		}
		if !commitHasMissingObjects(ctx, cacheDir, t) {
			continue
		}
		seen[t] = true
		refs = append(refs, t)
	}
	if len(refs) == 0 {
		return
	}
	prev := result.Phase
	result.Phase = "backfill_blobs"
	if err := FetchFromURL(ctx, cacheDir, cloneURL, URLFetchOptions{
		Refs: refs,
		Env:  env,
	}); err != nil {
		// Keep prior phase on soft failure; caller already has connectivity.
		result.Phase = prev
		return
	}
	// If still missing after fetch, leave phase as backfill_blobs for metrics;
	// worktree may still fail — better visible than silent connected.
	for _, t := range refs {
		if commitHasMissingObjects(ctx, cacheDir, t) {
			return
		}
	}
	if prev != "" {
		result.Phase = prev
	}
}

// missingProbeTimeout bounds the object-graph walk that decides whether a commit
// is fully present. rev-list --objects --missing=print walks every reachable
// object, and on a shallow multi-GB bare it can sit in network I/O for an hour
// or more. The caller holds the repo flock across this call, so an unbounded
// probe blocks every peer waiting on the same repo until their context dies —
// the scheduler then reports "context deadline exceeded" with no hint that the
// probe is the culprit.
//
// This is a liveness guard, not a correctness knob: a probe that cannot finish
// in time is treated as "objects are missing", which is the conservative answer
// this function already gives on error.
const missingProbeTimeout = 10 * time.Second

func commitHasMissingObjects(ctx context.Context, cacheDir, commit string) bool {
	commit = strings.TrimSpace(commit)
	if commit == "" {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, missingProbeTimeout)
	defer cancel()
	// --missing=print emits "?oid" lines for promisor/absent objects.
	out, err := gitOutputWithEnvContext(ctx, cacheDir, nil, nil, "rev-list", "--objects", "--missing=print", commit)
	if err != nil {
		return true
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "?") {
			return true
		}
	}
	return false
}

func allHistoryConnected(ctx context.Context, cacheDir, primary string, others []string) (bool, error) {
	for _, other := range others {
		connected, err := TargetedHistoryConnected(ctx, cacheDir, primary, other)
		if err != nil {
			return false, err
		}
		if !connected {
			return false, nil
		}
	}
	return true, nil
}

func connectivityOthers(primary string, commitIDs, connectTo []string) []string {
	src := commitIDs
	if len(connectTo) > 0 {
		src = connectTo
	}
	out := make([]string, 0, len(src))
	seen := map[string]bool{}
	for _, c := range src {
		c = strings.TrimSpace(c)
		if c == "" || c == primary || seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}
