// internal/gitops/clone_both_checkhead_test.go
package gitops

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// CheckHead gets a directory holding head's .mpr and nothing else, after the
// fetch and before either checkout.
func TestCloneBoth_CheckHeadSeesOnlyHeadMprBeforeCheckout(t *testing.T) {
	dir, baseSha, headSha := sparseFixture(t)
	var phases []string
	var sawFiles []string
	var sawContent string
	res, err := CloneBoth(context.Background(), t.TempDir(), CloneBothRequest{
		RepoURL: "file://" + dir, BaseSha: baseSha, HeadSha: headSha,
		OnStep: func(s string) { phases = append(phases, s) },
		CheckHead: func(_ context.Context, probe string) error {
			entries, _ := os.ReadDir(probe)
			for _, e := range entries {
				sawFiles = append(sawFiles, e.Name())
			}
			b, _ := os.ReadFile(filepath.Join(probe, "App.mpr"))
			sawContent = string(b)
			// Neither model checkout has happened yet.
			if _, err := os.Stat(filepath.Join(filepath.Dir(probe), "base")); !os.IsNotExist(err) {
				t.Errorf("base worktree exists when CheckHead runs")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("CloneBoth: %v", err)
	}
	t.Cleanup(func() { Cleanup(res.WorkDir) })

	if strings.Join(sawFiles, ",") != "App.mpr" || sawContent != "model v2" {
		t.Errorf("CheckHead saw %v with App.mpr = %q, want only head's App.mpr (\"model v2\")", sawFiles, sawContent)
	}
	if got, want := strings.Join(phases, ","), "fetch,version,base,head,prefetch"; got != want {
		t.Errorf("phases = %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(res.WorkDir, "head-probe")); !os.IsNotExist(err) {
		t.Errorf("head-probe left behind in the workdir")
	}
}

// A CheckHead refusal stops the clone, comes back unwrapped, and leaves no
// workdir behind.
func TestCloneBoth_CheckHeadErrorStopsTheClone(t *testing.T) {
	dir, baseSha, headSha := sparseFixture(t)
	workRoot := t.TempDir()
	refused := errors.New("version not installed")
	_, err := CloneBoth(context.Background(), workRoot, CloneBothRequest{
		RepoURL: "file://" + dir, BaseSha: baseSha, HeadSha: headSha,
		CheckHead: func(context.Context, string) error { return refused },
	})
	if err != refused {
		t.Errorf("err = %v, want CheckHead's own error value, unwrapped", err)
	}
	if entries, _ := os.ReadDir(workRoot); len(entries) != 0 {
		t.Errorf("workdir left behind: %v", entries)
	}
}

// Not exactly one root .mpr: the probe is skipped, the clone goes on.
func TestCloneBoth_CheckHeadSkippedWithoutASingleMpr(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=mera", "GIT_AUTHOR_EMAIL=mera@example.invalid",
			"GIT_COMMITTER_NAME=mera", "GIT_COMMITTER_EMAIL=mera@example.invalid")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("-c", "init.defaultBranch=main", "init")
	run("config", "uploadpack.allowAnySHA1InWant", "true")
	run("config", "uploadpack.allowFilter", "true")
	for _, n := range []string{"A.mpr", "B.mpr"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("add", ".")
	run("commit", "-m", "two models")
	sha := run("rev-parse", "HEAD")

	called := false
	res, err := CloneBoth(context.Background(), t.TempDir(), CloneBothRequest{
		RepoURL: "file://" + dir, BaseSha: sha, HeadSha: sha,
		CheckHead: func(context.Context, string) error { called = true; return nil },
	})
	if err != nil {
		t.Fatalf("CloneBoth: %v", err)
	}
	t.Cleanup(func() { Cleanup(res.WorkDir) })
	if called {
		t.Error("CheckHead ran with two root .mpr files; it should be skipped")
	}
}

// Running out of our own deadline is ErrCloneTimeout, matchable with
// errors.Is. (No PAT here: a file:// URL refuses one. Redaction of the git
// error underneath is redact's own, unchanged.)
func TestCloneBoth_DeadlineIsErrCloneTimeout(t *testing.T) {
	dir, baseSha, headSha := sparseFixture(t)
	old := cloneBothTimeout
	cloneBothTimeout = 2 * time.Second
	t.Cleanup(func() { cloneBothTimeout = old })

	_, err := CloneBoth(context.Background(), t.TempDir(), CloneBothRequest{
		RepoURL: "file://" + dir, BaseSha: baseSha, HeadSha: headSha,
		// Hold the clone until the deadline, so the next git step fails on it.
		CheckHead: func(ctx context.Context, _ string) error { <-ctx.Done(); return nil },
	})
	if !errors.Is(err, ErrCloneTimeout) {
		t.Fatalf("err = %v, want ErrCloneTimeout", err)
	}
}
