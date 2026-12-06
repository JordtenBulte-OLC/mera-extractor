// internal/versions/run.go
//
// Package versions installs and removes Mendix mx toolsets and mxcli builds
// on their volumes (/opt/mx, /opt/mxcli) at runtime, for the admin jobs of
// MERA-stage9.md Phase 5. It knows the disk layout and the tools; the HTTP
// side, the job queue and the leases live in internal/api.
//
// Every install has the same shape: build the new tree under a dot-name
// (.staging-…), check it, then os.Rename it into place. A dot-name is
// invisible to mx.ListVersions (not version-like) and to the mxcli listing,
// and rename within one volume is atomic, so a reader never sees half a
// version and no lock is needed between installer and resolver. A crash
// leaves only dot-names behind, which Sweep removes at the next start.
package versions

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Logf receives one line of a job's output at a time.
type Logf func(line string)

// waitDelay bounds how long Wait keeps reading output after the process
// itself is gone (a grandchild holding the pipe). See gitops.gitWaitDelay.
const waitDelay = 5 * time.Second

// command is exec.CommandContext with the whole process tree killed on
// cancel: fetch-mx.sh is bash running curl and tar, and killing only bash
// would leave the download running after the job had failed.
func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = waitDelay
	ownProcessGroup(cmd)
	return cmd
}

// lineWriter turns a byte stream into Logf lines. It splits on "\n" and on
// "\r", because curl's --progress-bar redraws one line with "\r", and drops
// those progress redraws: a 1.6 GB download would otherwise be thousands of
// "#####  23.4%" lines pushing everything useful out of the job's log tail.
type lineWriter struct {
	mu   sync.Mutex
	logf Logf
	buf  []byte
}

// A redraw is bar characters with an optional percentage. That includes
// curl's opening "#=#=#" animation (seen for real in the first container
// run) and fetch-mx.sh's "=====" banner rules, which are no loss.
var progressLine = regexp.MustCompile(`^[#=O\-\s]*(\d{1,3}(\.\d)?%)?\s*$`)

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexAny(w.buf, "\r\n")
		if i < 0 {
			break
		}
		w.emit(string(w.buf[:i]))
		w.buf = w.buf[i+1:]
	}
	return len(p), nil
}

func (w *lineWriter) emit(line string) {
	line = strings.TrimRight(line, " \t")
	if line == "" || progressLine.MatchString(line) {
		return
	}
	w.logf(line)
}

// Flush emits an unterminated last line.
func (w *lineWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) > 0 {
		w.emit(string(w.buf))
		w.buf = nil
	}
}

var _ io.Writer = (*lineWriter)(nil)
