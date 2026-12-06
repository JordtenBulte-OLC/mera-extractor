// internal/versions/mx.go
package versions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Validation levels for an installed mx version. See MERA-stage9.md Phase 5:
// "smoke" means mx starts and lists its commands, nothing more; "diff" is set
// only by hand, after a real extraction on that version checked out.
const (
	ValidationNone  = "none"
	ValidationSmoke = "smoke"
	ValidationDiff  = "diff"
)

// DefaultInstallTimeout is MERA_MX_INSTALL_TIMEOUT's default: a 1.6 GB
// download, an extraction and a trim.
const DefaultInstallTimeout = 30 * time.Minute

// MetaFile sits in each version dir the installer wrote.
const MetaFile = ".mera.json"

// Meta is MetaFile's content.
type Meta struct {
	InstalledAt *time.Time `json:"installedAt"`
	Validation  string     `json:"validation"`
	SizeBytes   int64      `json:"sizeBytes,omitempty"`
}

// MxStore manages /opt/mx.
type MxStore struct {
	Root        string        // /opt/mx (MERA_MX_ROOT)
	FetchScript string        // /usr/local/lib/mera/fetch-mx.sh (MERA_FETCH_MX)
	Scratch     string        // /work/.mx-fetch-scratch (MX_FETCH_SCRATCH)
	Timeout     time.Duration // MERA_MX_INSTALL_TIMEOUT; zero means DefaultInstallTimeout
}

// Install adds version under Root. version must already have passed
// mx.IsVersionLike; jobID makes the staging name unique.
//
// Order (MERA-stage9.md Phase 5): fetch-mx.sh add-trimmed-version into
// Root/.staging-<v>-<job>; smoke test the staged mx; write MetaFile; rename
// into place; drop the scratch. On any failure the staging dir and the
// scratch are removed and the error returned.
//
// MetaFile is written before the rename, not after as the spec lists it, so
// the version appears with its metadata in the same atomic step.
func (s *MxStore) Install(ctx context.Context, version, jobID string, logf Logf) (err error) {
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = DefaultInstallTimeout
	}
	staging := filepath.Join(s.Root, ".staging-"+version+"-"+jobID)
	final := filepath.Join(s.Root, version)
	if _, err := os.Lstat(final); err == nil {
		return fmt.Errorf("%s is already installed", version)
	}
	defer func() {
		if err != nil {
			if rmErr := os.RemoveAll(staging); rmErr != nil {
				logf("could not remove " + staging + ": " + rmErr.Error())
			}
		}
		s.clean(version, logf)
	}()

	if err := os.MkdirAll(s.Scratch, 0o755); err != nil {
		return fmt.Errorf("scratch dir: %w", err)
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := s.fetch(runCtx, logf, "add-trimmed-version", version, staging); err != nil {
		if runCtx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("fetch-mx.sh add-trimmed-version %s: timed out after %s", version, timeout)
		}
		return fmt.Errorf("fetch-mx.sh add-trimmed-version %s: %w", version, err)
	}

	tree := filepath.Join(staging, version)
	bin := filepath.Join(tree, "modeler", "mx")
	if info, err := os.Stat(bin); err != nil || info.IsDir() {
		return fmt.Errorf("fetch-mx.sh finished but produced no %s", filepath.Join(version, "modeler", "mx"))
	}
	if err := Smoke(ctx, bin); err != nil {
		return err
	}
	logf("smoke test passed: mx starts and lists the diff command")

	size, err := DirSize(tree)
	if err != nil {
		return fmt.Errorf("size of the staged tree: %w", err)
	}
	now := time.Now().UTC()
	if err := writeMeta(tree, Meta{InstalledAt: &now, Validation: ValidationSmoke, SizeBytes: size}); err != nil {
		return err
	}
	if err := os.Rename(tree, final); err != nil {
		return fmt.Errorf("move into place: %w", err)
	}
	if err := os.RemoveAll(staging); err != nil {
		logf("installed, but could not remove " + staging + ": " + err.Error())
	}
	logf(fmt.Sprintf("installed %s (%d MB)", version, size>>20))
	return nil
}

// clean is `fetch-mx.sh clean <v>`, best effort: a failure here leaves
// scratch for the next startup sweep, it does not fail the job.
func (s *MxStore) clean(version string, logf Logf) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := s.fetch(ctx, logf, "clean", version, ""); err != nil {
		logf("fetch-mx.sh clean " + version + ": " + err.Error())
	}
}

func (s *MxStore) fetch(ctx context.Context, logf Logf, verb, version, dest string) error {
	cmd := command(ctx, "bash", s.FetchScript, verb, version)
	cmd.Dir = s.Scratch
	cmd.Env = append(os.Environ(), "MX_FETCH_SCRATCH="+s.Scratch)
	if dest != "" {
		cmd.Env = append(cmd.Env, "MX_BINARIES_DIR="+dest)
	}
	lw := &lineWriter{logf: logf}
	cmd.Stdout, cmd.Stderr = lw, lw
	err := cmd.Run()
	lw.Flush()
	return err
}

// Smoke checks that an mx binary starts: `mx --help` must list a diff
// command and show neither crash signature fetch-mx.sh's probe looks for.
//
// Correction, logged 2026-12-06: the spec asked for "starts and exits 0".
// Real mx exits 1 for --help (and for diff --help and --version), on all seven
// versions in the image, checked in the container. So the exit code is only
// required to be a normal 0 or 1, never a signal, and the evidence that mx
// really started is the command list it prints.
func Smoke(ctx context.Context, bin string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := command(ctx, bin, "--help")
	out, err := cmd.CombinedOutput()
	text := string(out)
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee) && (ee.ExitCode() == 0 || ee.ExitCode() == 1):
	default:
		return fmt.Errorf("smoke test: mx --help: %v: %s", err, firstLines(text, 5))
	}
	for _, crash := range []string{"Unhandled exception", "Couldn't find a valid ICU package"} {
		if strings.Contains(text, crash) {
			return fmt.Errorf("smoke test: mx crashed at startup (%s): %s", crash, firstLines(text, 5))
		}
	}
	if !diffCommand.MatchString(text) {
		return fmt.Errorf("smoke test: mx --help does not list a diff command: %s", firstLines(text, 5))
	}
	return nil
}

var diffCommand = regexp.MustCompile(`(?m)^\s+diff\s`)

func firstLines(s string, n int) string {
	lines := strings.SplitN(strings.TrimSpace(s), "\n", n+1)
	if len(lines) > n {
		lines = lines[:n]
	}
	return strconv.Quote(strings.Join(lines, " | "))
}

// ReadMeta returns version's metadata. No MetaFile (a version from an older
// image) is not an error: it reports validation "none" and no install time.
func (s *MxStore) ReadMeta(version string) (Meta, error) {
	b, err := os.ReadFile(filepath.Join(s.Root, version, MetaFile))
	if errors.Is(err, fs.ErrNotExist) {
		return Meta{Validation: ValidationNone}, nil
	}
	if err != nil {
		return Meta{Validation: ValidationNone}, err
	}
	var m Meta
	if err := json.Unmarshal(b, &m); err != nil {
		return Meta{Validation: ValidationNone}, fmt.Errorf("%s: %w", MetaFile, err)
	}
	if m.Validation == "" {
		m.Validation = ValidationNone
	}
	return m, nil
}

// SetValidation records a validation level by hand.
func (s *MxStore) SetValidation(version, validation string) (Meta, error) {
	m, err := s.ReadMeta(version)
	if err != nil {
		return Meta{}, err
	}
	m.Validation = validation
	return m, writeMeta(filepath.Join(s.Root, version), m)
}

// writeMeta replaces MetaFile atomically (temp file, then rename).
func writeMeta(dir string, m Meta) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, MetaFile+".tmp")
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", MetaFile, err)
	}
	return os.Rename(tmp, filepath.Join(dir, MetaFile))
}

// MoveToTrash renames version to Root/.trash-<v>-<ts>, which takes it out of
// mx.ListVersions at once; RemoveTrash deletes it later, in a job.
func (s *MxStore) MoveToTrash(version string, now time.Time) (string, error) {
	trash := filepath.Join(s.Root, fmt.Sprintf(".trash-%s-%d", version, now.UnixNano()))
	if err := os.Rename(filepath.Join(s.Root, version), trash); err != nil {
		return "", err
	}
	return trash, nil
}

// DirSize adds up regular file sizes under root, without following symlinks.
func DirSize(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total, err
}
