// internal/gitops/clone.go
package gitops

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Cleanup removes everything CloneBoth created. Call it once you're done
// reading from WorkDir — via `defer` when the whole lifecycle fits in one
// request, as it does for /extract.
//
// The bare repo, its worktrees, and the
// .git/worktrees administrative entries that link them all live under the
// same WorkDir, so one recursive remove takes the lot. No `git worktree
// prune` is needed — there is nothing left behind to prune against.
func Cleanup(workDir string) error {
	return os.RemoveAll(workDir)
}

// gitWaitDelay bounds how long a git command's Wait may keep reading output
// after the process was killed or exited. Package-level so a test can shrink it.
//
// ▶ Why it's needed even with ownProcessGroup: Wait does not return when the
// process exits, it returns when the stdout/stderr pipes hit EOF — and any
// surviving descendant still holds them. Without a WaitDelay that is an
// unbounded hang in the HTTP handler (the 2026-10-18 incident: no "←" log line
// at all, long after the deadline). ownProcessGroup kills the descendants;
// this is the backstop for the ones it can't (another group, or non-unix).
var gitWaitDelay = 5 * time.Second

// newGitCmd is the one place git subprocesses are built, so the kill and
// wait behaviour above applies to every call in this package.
func newGitCmd(ctx context.Context, dir string, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.WaitDelay = gitWaitDelay
	ownProcessGroup(cmd)
	return cmd
}

// gitEnv is the environment for a git command that may hit the network.
func gitEnv(helperPath string) []string {
	env := append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0", // never hang on an interactive credential prompt
	)
	// An empty helperPath means no credentials were supplied (public repo, or
	// a file:// fixture repo in a test). Configuring `store --file=` with an
	// empty path would make git error rather than fall through to anonymous.
	if helperPath != "" {
		env = append(env,
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=credential.helper",
			"GIT_CONFIG_VALUE_0=store --file="+helperPath,
		)
	}
	return env
}

// runGitToFile runs git with stdout going to out: for blob payloads, which
// can be large and are binary. Errors carry stderr only.
func runGitToFile(ctx context.Context, dir, helperPath string, out *os.File, args ...string) error {
	cmd := newGitCmd(ctx, dir, gitEnv(helperPath), args...)
	var stderr strings.Builder
	cmd.Stdout, cmd.Stderr = out, &stderr
	if err := cmd.Run(); err != nil {
		cause := err
		if ctx.Err() != nil {
			cause = ctx.Err()
		}
		return fmt.Errorf("git %v: %w: %s", args, cause, stderr.String())
	}
	return nil
}

func runGit(ctx context.Context, dir, helperPath string, args ...string) error {
	out, err := newGitCmd(ctx, dir, gitEnv(helperPath), args...).CombinedOutput()
	if err != nil {
		// Name the cause. A killed git's output is often just progress lines
		// ("Updating files: 72%..."), which on their own read like success; a
		// deadline is the thing the reader actually needs to see.
		cause := err
		if ctx.Err() != nil {
			cause = ctx.Err()
		}
		return fmt.Errorf("git %v: %w: %s", args, cause, string(out))
	}
	return nil
}

// writeCredentialHelper drops a 0600 .git-credentials file in dir and returns
// its path, or ("", nil) when no PAT was supplied. The caller owns removing it.
func writeCredentialHelper(dir, repoURL, username, pat string) (string, error) {
	if pat == "" {
		return "", nil
	}
	host, err := hostOf(repoURL)
	if err != nil {
		return "", err
	}
	helperPath := filepath.Join(dir, ".git-credentials")
	credLine := fmt.Sprintf("https://%s:%s@%s\n",
		url.QueryEscape(username), url.QueryEscape(pat), host)
	if err := os.WriteFile(helperPath, []byte(credLine), 0600); err != nil {
		return "", fmt.Errorf("write credential helper: %w", err)
	}
	return helperPath, nil
}

var shaPattern = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)

// validateSha rejects anything that is not a plain hex object name before it
// reaches an argv. Without this, a caller-supplied value beginning with "-"
// is read by git as a flag — `--upload-pack=...` on fetch is the classic one.
// The 7..64 range covers abbreviated names through a future SHA-256 object ID.
func validateSha(field, sha string) error {
	if sha == "" {
		return fmt.Errorf("%s is required", field)
	}
	if !shaPattern.MatchString(sha) {
		return fmt.Errorf("%s %q is not a valid commit hash", field, sha)
	}
	return nil
}

func hostOf(repoURL string) (string, error) {
	u, err := url.Parse(repoURL)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid repoUrl %q", repoURL)
	}
	return u.Host, nil
}

// FindMpr locates the model file without assuming a name — App.mpr is a
// common default, but your own test app is named MERA.mpr.
func FindMpr(workDir string) (string, error) {
	matches, err := filepath.Glob(filepath.Join(workDir, "*.mpr"))
	if err != nil {
		return "", fmt.Errorf("glob for .mpr in %q: %w", workDir, err)
	}
	if len(matches) == 0 {
		return "", errors.New("no .mpr file found in checkout")
	}
	return matches[0], nil
}

// redact strips the PAT out of an error message before it can reach a log
// or an HTTP response. git sometimes echoes the remote URL — including
// embedded credentials, if any ever leaked in — back in its own errors.
func redact(err error, secret string) error {
	if secret == "" || err == nil {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), secret, "***"))
}
