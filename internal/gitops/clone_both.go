// internal/gitops/clone_both.go
package gitops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type CloneBothRequest struct {
	RepoURL  string
	Username string // "pat" for Mendix Team Server
	Pat      string
	BaseSha  string
	HeadSha  string

	// OnStep, if set, is called as each phase of the clone begins: "fetch"
	// (init, remote, the one blob-less fetch), "base" and "head" (worktree
	// add, sparse set, the lazy-blob checkout), then "prefetch" (the
	// text-diff blob batch). Calls are sequential, on the caller's goroutine.
	//
	// ▶ Why: on 2026-12-16 a much larger app hit the 180s deadline twice,
	// and the log could only say "clone:3m0s" and that `reset --hard` was
	// the git command that died: not which side, nor how long the fetch had
	// taken. The caller turns these into sub-step timings on the stages line.
	OnStep func(step string)

	// CheckHead, if set, runs right after the fetch and before either model
	// checkout, with a directory holding ONLY head's root .mpr (MPRv2 keeps
	// the model in mprcontents/, which is not there). A non-nil error stops
	// the clone and is returned as is, not redacted or wrapped, so the
	// caller can match its type. It must not carry the PAT.
	//
	// ▶ Why: the head's Mendix version decides whether this extractor can
	// diff the commit at all, and the model checkouts are the slow part (2m+
	// on a large app, 2026-12-16). `mx show-version` reads the version from
	// the .mpr's SQLite metadata alone. Confirmed 2026-12-16 against mx
	// 11.13.0 and 10.24.26: same answer with and without mprcontents/.
	//
	// The probe is best effort. If the root has no single .mpr, or fetching
	// it fails for a reason other than the deadline, CheckHead is skipped
	// and the full checkout reports the problem the way it always has.
	CheckHead func(ctx context.Context, dir string) error
}

// ErrCloneTimeout marks a CloneBoth that ran out of its own deadline
// (MERA_CLONE_TIMEOUT), as opposed to failing outright. Match with errors.Is.
var ErrCloneTimeout = errors.New("clone timed out")

type CloneBothResult struct {
	WorkDir string `json:"workDir"` // caller is responsible for Cleanup(WorkDir)
	RepoDir string `json:"repoDir"` // the bare object store; what TextDiffs runs against
	BaseDir string `json:"baseDir"` // worktree checked out at BaseSha
	HeadDir string `json:"headDir"` // worktree checked out at HeadSha
}

// cloneBothTimeout is generous compared with Clone's 120s: this does one
// fetch, two model-only checkouts and one text-diff prefetch, each lazy-blob
// step its own network round trip. Package-level so a test can shrink it;
// SetCloneBothTimeout is the startup knob (MERA_CLONE_TIMEOUT).
//
// ▶ Why 20 minutes (since 2026-12-16; was 3m, before that 5m): the old
// limits were sized for a synchronous /extract, where the Mendix caller held
// its HTTP connection open for 300s and had to see this error first. Since
// stage 9 Phase 3 nobody waits on the clone: POST answers 202 and each poll
// is instant. Meanwhile a real, much larger app needed fetch 47s plus over 2
// minutes per model checkout, and failed at 3m every time. The deadline
// stays as a backstop only: a stuck Team Server must not hold one of the
// MERA_MAX_JOBS slots forever.
//
// Keep it below MERA_WORKSPACE_TTL (30m): the clone dir only gets its
// heartbeat once CloneBoth returns, so a clone running past the TTL could
// be reclaimed by the janitor mid-checkout. main.go warns if it is not.
//
// History: on 2026-10-30 Team Server served blobs at ~90 KB/s and a pair
// that had cloned in seconds on 10-21 spent 5+ minutes in the base checkout.
var cloneBothTimeout = 20 * time.Minute

// CloneBothTimeout is the deadline in force, for main.go's startup check.
func CloneBothTimeout() time.Duration { return cloneBothTimeout }

// SetCloneBothTimeout replaces the CloneBoth deadline. Call once at startup,
// before serving.
func SetCloneBothTimeout(d time.Duration) {
	if d > 0 {
		cloneBothTimeout = d
	}
}

// modelPaths is the sparse-checkout set for both worktrees, in non-cone
// (gitignore-style) syntax: everything mx and mxcli read, and nothing else.
// mprcontents/ is the MPRv2 per-unit store; absent on MPRv1 apps, harmless.
//
// ▶ Why not javasource/, theme/ etc. as well: nothing reads them from a
// worktree. TextDiffs works on the object store, and needs only the blobs
// that CHANGED — prefetchTextDiffBlobs pulls exactly those. Checking the
// folders out would download every unchanged Java file, every jar in
// userlib/ and every widget .mpk, twice, which is what a marketplace-module
// update turned into a 300s timeout on 2026-10-18.
//
// UNVERIFIED against a real app beyond the .mpr itself: if mx or mxcli turns
// out to read something else from the project directory (widgets/*.mpk is
// the likeliest candidate), it fails loudly in PrepareMpr/Diff/Describe, and
// the fix is one more entry here.
var modelPaths = []string{"*.mpr", "mprcontents/"}

// CloneBoth materialises two commits of the same repository side by side, so
// `mx diff` has a real base and a real head to compare.
//
// Layout under the returned WorkDir:
//
//	repo.git/   bare object store — the only thing that talks to the network
//	base/       worktree, detached at BaseSha
//	head/       worktree, detached at HeadSha
//
// The repo is bare on purpose. A worktree needs a real repository — a loose
// .mpr sitting in a directory is not enough, which cost this project a
// detour once already — but nothing ever reads the *main* working tree, and
// a bare repo means there isn't one to leave empty or to accidentally read
// from. It also sidesteps `git worktree add` against an unborn HEAD.
func CloneBoth(ctx context.Context, workRoot string, req CloneBothRequest) (CloneBothResult, error) {
	if err := validateSha("baseSha", req.BaseSha); err != nil {
		return CloneBothResult{}, err
	}
	if err := validateSha("headSha", req.HeadSha); err != nil {
		return CloneBothResult{}, err
	}

	workDir, err := os.MkdirTemp(workRoot, "clone-both-*")
	if err != nil {
		return CloneBothResult{}, fmt.Errorf("create workdir under %q: %w", workRoot, err)
	}
	fail := func(err error) (CloneBothResult, error) {
		os.RemoveAll(workDir)
		return CloneBothResult{}, redact(err, req.Pat)
	}

	repoDir := filepath.Join(workDir, "repo.git")
	if err := os.Mkdir(repoDir, 0o700); err != nil {
		return fail(fmt.Errorf("create repo dir: %w", err))
	}

	// The credential file sits beside the repo rather than inside it. With a
	// bare repo there is no working tree for it to pollute, and keeping the
	// secret out of anything git might enumerate or archive is free here.
	helperPath, err := writeCredentialHelper(workDir, req.RepoURL, req.Username, req.Pat)
	if err != nil {
		return fail(err)
	}
	if helperPath != "" {
		// Note the ordering: this must outlive the `worktree add` calls, not
		// just the fetch. Under --filter=blob:none the checkout itself is what
		// pulls the file contents, and that hits the network authenticated.
		defer os.Remove(helperPath)
	}

	ctx, cancel := context.WithTimeout(ctx, cloneBothTimeout)
	defer cancel()

	baseDir := filepath.Join(workDir, "base")
	headDir := filepath.Join(workDir, "head")

	// phase, when non-empty, marks the first git command of a phase; OnStep
	// fires just before that command runs.
	type step struct {
		dir   string
		args  []string
		phase string
	}
	steps := []step{
		{repoDir, []string{"init", "--bare"}, "fetch"},
		{repoDir, []string{"remote", "add", "origin", req.RepoURL}, ""},
		// One fetch, both commits. Fetching by raw object name requires the
		// server to allow unadvertised wants; Team Server does, which is what
		// Clone has been relying on all along.
		{repoDir, []string{"fetch", "--filter=blob:none", "--no-tags", "origin", req.BaseSha, req.HeadSha}, ""},
	}
	const fetchStep = 2 // index of the fetch above; CheckHead runs after it
	for _, side := range []struct{ name, dir, sha string }{{"base", baseDir, req.BaseSha}, {"head", headDir, req.HeadSha}} {
		steps = append(steps,
			// --detach is explicit. Without it `worktree add <path> <commit-ish>`
			// will DWIM a branch named after the path's basename in some cases,
			// and we never want a branch here. --no-checkout because the
			// sparse set must be in place BEFORE the first checkout, or git
			// downloads the whole tree anyway.
			step{repoDir, []string{"worktree", "add", "--no-checkout", "--detach", side.dir, side.sha}, side.name},
			// Per-worktree: git enables extensions.worktreeConfig on its own,
			// so base and head each get their own sparse file and the bare
			// repo stays unaffected. Confirmed on git 2.39 (the image's).
			step{side.dir, append([]string{"sparse-checkout", "set", "--no-cone"}, modelPaths...), ""},
			// The actual checkout. Lazily fetches the model blobs, in one
			// batched request per side.
			step{side.dir, []string{"reset", "--hard", "--quiet"}, ""},
		)
	}
	steps = append(steps, step{repoDir, prefetchTextDiffBlobsArgs(req.BaseSha, req.HeadSha), "prefetch"})

	// timeoutOr names our own deadline when that is what stopped git. The
	// sentinel goes in front of the redacted error, because redact flattens
	// the chain and errors.Is could not find DeadlineExceeded through it.
	timeoutOr := func(err error) error {
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("%w after %s: %w", ErrCloneTimeout, cloneBothTimeout, redact(err, req.Pat))
		}
		return redact(err, req.Pat)
	}

	for i, s := range steps {
		if s.phase != "" && req.OnStep != nil {
			req.OnStep(s.phase)
		}
		if err := runGit(ctx, s.dir, helperPath, s.args...); err != nil {
			os.RemoveAll(workDir)
			return CloneBothResult{}, timeoutOr(err)
		}
		// The version probe goes between the fetch (step 3) and the first
		// checkout: trees are local by then, no model blob is yet.
		if i == fetchStep && req.CheckHead != nil {
			if req.OnStep != nil {
				req.OnStep("version")
			}
			probeDir := filepath.Join(workDir, "head-probe")
			ok, err := probeHeadMpr(ctx, repoDir, helperPath, req.HeadSha, probeDir)
			if err != nil {
				os.RemoveAll(workDir)
				return CloneBothResult{}, timeoutOr(err)
			}
			if ok {
				if err := req.CheckHead(ctx, probeDir); err != nil {
					os.RemoveAll(workDir)
					return CloneBothResult{}, err
				}
			}
			os.RemoveAll(probeDir)
		}
	}

	// Fail here rather than three layers deep in mx.PrepareMpr, and say which
	// side is at fault while we still know.
	if _, err := FindMpr(baseDir); err != nil {
		return fail(fmt.Errorf("base worktree at %s: %w", req.BaseSha, err))
	}
	if _, err := FindMpr(headDir); err != nil {
		return fail(fmt.Errorf("head worktree at %s: %w", req.HeadSha, err))
	}

	return CloneBothResult{WorkDir: workDir, RepoDir: repoDir, BaseDir: baseDir, HeadDir: headDir}, nil
}

// probeHeadMpr writes sha's root-level .mpr into dir, which it creates, and
// reports whether it did. Only that one blob crosses the network. It returns
// (false, nil) when the root does not hold exactly one .mpr; the caller then
// skips the check, and FindMpr after the real checkout reports it as before.
// An error is only returned for the deadline, which the caller cannot skip.
func probeHeadMpr(ctx context.Context, repoDir, helperPath, sha, dir string) (bool, error) {
	names, err := runGitOutput(ctx, repoDir, "ls-tree", "--name-only", sha)
	if err != nil {
		return false, deadlineOnly(ctx, err)
	}
	var mprs []string
	for _, n := range strings.Split(names, "\n") {
		if strings.HasSuffix(n, ".mpr") {
			mprs = append(mprs, n)
		}
	}
	if len(mprs) != 1 {
		return false, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, nil
	}
	f, err := os.Create(filepath.Join(dir, mprs[0]))
	if err != nil {
		return false, nil
	}
	defer f.Close()
	if err := runGitToFile(ctx, repoDir, helperPath, f, "cat-file", "blob", sha+":"+mprs[0]); err != nil {
		return false, deadlineOnly(ctx, err)
	}
	return true, nil
}

// deadlineOnly keeps err only if the context has expired: a probe that fails
// for any other reason is skipped, not fatal (degrade, don't fail).
func deadlineOnly(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return err
	}
	return nil
}

// prefetchTextDiffBlobsArgs is a `git diff --numstat` over the same paths and
// rename detection TextDiffs uses. Its output is discarded; it runs for its
// side effect: computing line counts makes git batch-fetch every blob the real
// diff will need, while the credential file still exists.
//
// ▶ Why this step exists: TextDiffs runs later with NO credentials, so any
// blob it lacks becomes a lazy fetch that fails as an auth error far from any
// auth code (gap analysis §5.2's trap). Before sparse checkout the full
// worktree checkouts happened to fetch everything. Now this is the guarantee,
// and it must stay in step with TextDiffs' pathspecs and -M.
func prefetchTextDiffBlobsArgs(baseSha, headSha string) []string {
	args := []string{"diff", "--numstat", "-M", baseSha, headSha, "--"}
	return append(args, DefaultTextDiffPaths...)
}
