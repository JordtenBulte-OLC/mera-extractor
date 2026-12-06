// internal/versions/versions_test.go
package versions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) logf(s string) { l.mu.Lock(); l.lines = append(l.lines, s); l.mu.Unlock() }
func (l *logLines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

func fakeStore(t *testing.T, mode string) (*MxStore, *logLines) {
	t.Helper()
	t.Setenv("FAKE_FETCH_MODE", mode)
	root := t.TempDir()
	script, err := filepath.Abs("testdata/fake-fetch-mx.sh")
	if err != nil {
		t.Fatal(err)
	}
	return &MxStore{
		Root: filepath.Join(root, "mx"), FetchScript: script,
		Scratch: filepath.Join(root, "scratch"), Timeout: 20 * time.Second,
	}, &logLines{}
}

// entries lists a directory, so each test can state exactly what the volume
// holds afterwards.
func entries(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func TestInstall_Succeeds(t *testing.T) {
	s, log := fakeStore(t, "ok")
	os.MkdirAll(s.Root, 0o755)
	if err := s.Install(context.Background(), "11.16.0", "adm_1", log.logf); err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	if got := strings.Join(entries(t, s.Root), ","); got != "11.16.0" {
		t.Errorf("/opt/mx holds %q, want only 11.16.0", got)
	}
	if got := entries(t, s.Scratch); len(got) != 0 {
		t.Errorf("scratch not cleaned: %v", got)
	}
	m, err := s.ReadMeta("11.16.0")
	if err != nil || m.Validation != ValidationSmoke || m.InstalledAt == nil || m.SizeBytes < 4096 {
		t.Errorf("meta = %+v, %v", m, err)
	}
	out := log.String()
	if !strings.Contains(out, "== downloading") || !strings.Contains(out, "smoke test passed") {
		t.Errorf("job log lacks the script's output or the smoke result:\n%s", out)
	}
	if strings.Contains(out, "%") {
		t.Errorf("progress-bar redraws reached the log:\n%s", out)
	}
}

func TestInstall_Failures(t *testing.T) {
	cases := []struct{ mode, want string }{
		{"fail", "fetch-mx.sh add-trimmed-version 11.16.0: exit status 1"},
		{"nomx", "produced no 11.16.0/modeler/mx"},
		{"crash", "Couldn't find a valid ICU package"},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			s, log := fakeStore(t, tc.mode)
			os.MkdirAll(s.Root, 0o755)
			err := s.Install(context.Background(), "11.16.0", "adm_1", log.logf)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
			if got := entries(t, s.Root); len(got) != 0 {
				t.Errorf("/opt/mx not empty after a failed install: %v", got)
			}
			if got := entries(t, s.Scratch); len(got) != 0 {
				t.Errorf("scratch not cleaned: %v", got)
			}
		})
	}
}

// A hung download is killed at the timeout, children included.
func TestInstall_TimeoutKillsTheWholeTree(t *testing.T) {
	s, log := fakeStore(t, "hang")
	os.MkdirAll(s.Root, 0o755)
	s.Timeout = time.Second
	start := time.Now()
	err := s.Install(context.Background(), "11.16.0", "adm_1", log.logf)
	if err == nil || !strings.Contains(err.Error(), "timed out after 1s") {
		t.Fatalf("err = %v", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("took %s to give up", d)
	}
	if got := entries(t, s.Root); len(got) != 0 {
		t.Errorf("/opt/mx not empty: %v", got)
	}
	b, err := os.ReadFile(filepath.Join(s.Scratch, "hang.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("the script's child (pid %d) outlived the timeout", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestInstall_RefusesAnInstalledVersion(t *testing.T) {
	s, log := fakeStore(t, "ok")
	os.MkdirAll(filepath.Join(s.Root, "11.16.0", "modeler"), 0o755)
	if err := s.Install(context.Background(), "11.16.0", "adm_1", log.logf); err == nil {
		t.Fatal("installed over an existing version")
	}
}

func TestMeta(t *testing.T) {
	s, _ := fakeStore(t, "ok")
	os.MkdirAll(filepath.Join(s.Root, "11.13.0", "modeler"), 0o755)
	if m, err := s.ReadMeta("11.13.0"); err != nil || m.Validation != ValidationNone || m.InstalledAt != nil {
		t.Errorf("no meta file: %+v %v", m, err)
	}
	if _, err := s.SetValidation("11.13.0", ValidationDiff); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.ReadMeta("11.13.0"); m.Validation != ValidationDiff {
		t.Errorf("after SetValidation: %+v", m)
	}
}

func TestMoveToTrashHidesTheVersion(t *testing.T) {
	s, _ := fakeStore(t, "ok")
	os.MkdirAll(filepath.Join(s.Root, "11.13.0", "modeler"), 0o755)
	trash, err := s.MoveToTrash("11.13.0", time.Unix(0, 42))
	if err != nil || filepath.Base(trash) != ".trash-11.13.0-42" {
		t.Fatalf("%s %v", trash, err)
	}
	if got := strings.Join(entries(t, s.Root), ","); got != ".trash-11.13.0-42" {
		t.Errorf("root holds %q", got)
	}
}

func TestSweep(t *testing.T) {
	root := t.TempDir()
	mx, mxcli, scratch := filepath.Join(root, "mx"), filepath.Join(root, "mxcli"), filepath.Join(root, "scratch")
	for _, d := range []string{
		filepath.Join(mx, "11.13.0", "modeler"),
		filepath.Join(mx, ".staging-11.16.0-adm_1", "11.16.0"),
		filepath.Join(mx, ".trash-11.12.0-1"),
		filepath.Join(mxcli, "v0.35.0"),
		filepath.Join(mxcli, ".staging-v0.36.0-adm_2"),
		filepath.Join(scratch, "mxbuild-11.16.0"),
	} {
		os.MkdirAll(d, 0o755)
	}
	os.WriteFile(filepath.Join(scratch, "mxbuild-11.16.0.tar.gz"), nil, 0o644)
	os.Symlink("v0.35.0", filepath.Join(mxcli, "current"))
	os.Symlink("v0.35.0", filepath.Join(mxcli, "current.new"))

	var log logLines
	Sweep(mx, mxcli, scratch, log.logf)
	if got := strings.Join(entries(t, mx), ","); got != "11.13.0" {
		t.Errorf("mx: %s", got)
	}
	if got := strings.Join(entries(t, mxcli), ","); got != "current,v0.35.0" {
		t.Errorf("mxcli: %s", got)
	}
	if got := entries(t, scratch); len(got) != 0 {
		t.Errorf("scratch: %v", got)
	}
	if n := strings.Count(log.String(), "removed"); n != 6 {
		t.Errorf("%d removals logged, want 6:\n%s", n, log.String())
	}
}

func TestSmokeAcceptsRealMxExitCodes(t *testing.T) {
	dir := t.TempDir()
	script := func(body string) string {
		p := filepath.Join(dir, fmt.Sprint(time.Now().UnixNano()))
		os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755)
		return p
	}
	ok := "echo 'List of available commands: '; echo '  diff   Compare'; "
	for name, tc := range map[string]struct {
		body string
		pass bool
	}{
		"exit 1 like real mx": {ok + "exit 1", true},
		"exit 0":              {ok + "exit 0", true},
		"exit 2":              {ok + "exit 2", false},
		"killed":              {ok + "kill -9 $$", false},
		"no diff command":     {"echo '  check  Check'; exit 1", false},
		"unhandled exception": {ok + "echo 'Unhandled exception. System.X'; exit 1", false},
	} {
		if err := Smoke(context.Background(), script(tc.body)); (err == nil) != tc.pass {
			t.Errorf("%s: err = %v, want pass=%v", name, err, tc.pass)
		}
	}
}

// fakeGitHub serves a releases API with one release whose asset is a shell
// script that answers --version like mxcli.
func fakeGitHub(t *testing.T, tag string, digest func(sum string) string) *httptest.Server {
	t.Helper()
	bin := []byte("#!/bin/sh\necho 'mxcli version " + tag + " (2026-12-01T00:00:00Z)'\n")
	h := sha256.Sum256(bin)
	sum := hex.EncodeToString(h[:])
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest", "/releases/tags/" + tag:
			json.NewEncoder(w).Encode(map[string]any{"tag_name": tag, "assets": []map[string]any{
				{"name": "mxcli-linux-arm64", "browser_download_url": srv.URL + "/wrong", "size": 1},
				{"name": "mxcli-linux-amd64", "browser_download_url": srv.URL + "/dl", "size": len(bin), "digest": digest(sum)},
			}})
		case "/dl":
			w.Write(bin)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func mxcliStore(t *testing.T, srv *httptest.Server) *MxcliStore {
	root := filepath.Join(t.TempDir(), "mxcli")
	os.MkdirAll(root, 0o755)
	return &MxcliStore{Root: root, Releases: srv.URL + "/releases", Arch: "amd64"}
}

func TestMxcliInstall(t *testing.T) {
	srv := fakeGitHub(t, "v0.36.0", func(sum string) string { return "sha256:" + sum })
	s := mxcliStore(t, srv)
	var log logLines
	tag, err := s.Install(context.Background(), "latest", "adm_1", log.logf)
	if err != nil || tag != "v0.36.0" {
		t.Fatalf("%s %v\n%s", tag, err, log.String())
	}
	if got := strings.Join(entries(t, s.Root), ","); got != "v0.36.0" {
		t.Errorf("root: %s (install must not activate)", got)
	}
	if !strings.Contains(log.String(), "sha256 matches") {
		t.Errorf("log:\n%s", log.String())
	}
	// Again: a no-op, not an error.
	if _, err := s.Install(context.Background(), "v0.36.0", "adm_2", log.logf); err != nil {
		t.Errorf("reinstall: %v", err)
	}
	if _, err := s.Install(context.Background(), "v9.9.9", "adm_3", log.logf); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("unknown tag: %v", err)
	}
}

func TestMxcliInstall_ChecksumMismatchLeavesNothing(t *testing.T) {
	srv := fakeGitHub(t, "v0.36.0", func(string) string { return "sha256:" + strings.Repeat("0", 64) })
	s := mxcliStore(t, srv)
	var log logLines
	if _, err := s.Install(context.Background(), "latest", "adm_1", log.logf); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("err = %v", err)
	}
	if got := entries(t, s.Root); len(got) != 0 {
		t.Errorf("root not empty: %v", got)
	}
}

func TestMxcliInstall_NoDigestIsLoggedNotFatal(t *testing.T) {
	srv := fakeGitHub(t, "v0.36.0", func(string) string { return "" })
	s := mxcliStore(t, srv)
	var log logLines
	if _, err := s.Install(context.Background(), "latest", "adm_1", log.logf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "not verified") || !strings.Contains(log.String(), "sha256 ") {
		t.Errorf("log:\n%s", log.String())
	}
}

// A reader resolving current/mxcli while activation flips back and forth
// never finds it missing.
func TestMxcliActivateIsAtomic(t *testing.T) {
	root := t.TempDir()
	s := &MxcliStore{Root: root}
	for _, v := range []string{"v0.9.0", "v0.35.0"} {
		os.MkdirAll(filepath.Join(root, v), 0o755)
		os.WriteFile(filepath.Join(root, v, "mxcli"), []byte(v), 0o755)
	}
	if err := s.Activate("v0.9.0"); err != nil {
		t.Fatal(err)
	}
	var stop atomic.Bool
	var misses, reads atomic.Int64
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				if _, err := os.ReadFile(filepath.Join(root, "current", "mxcli")); err != nil {
					misses.Add(1)
				}
				reads.Add(1)
			}
		}()
	}
	for i := range 2000 {
		if err := s.Activate([]string{"v0.35.0", "v0.9.0"}[i%2]); err != nil {
			t.Fatal(err)
		}
	}
	stop.Store(true)
	wg.Wait()
	if misses.Load() > 0 {
		t.Errorf("%d of %d reads found no current/mxcli during activation", misses.Load(), reads.Load())
	}
	if a, _ := s.Active(); a != "v0.9.0" {
		t.Errorf("active = %s", a)
	}
	if list, _ := s.List(); strings.Join(list, ",") != "v0.9.0,v0.35.0" {
		t.Errorf("List not in numeric order: %v", list)
	}
	if err := s.Remove("v0.9.0"); err == nil {
		t.Error("removed the active mxcli")
	}
	if err := s.Remove("v0.35.0"); err != nil {
		t.Error(err)
	}
	if err := s.Activate("v0.35.0"); err == nil {
		t.Error("activated a removed version")
	}
}
