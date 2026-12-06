// internal/api/adminversions_test.go
package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mera-extractor/internal/mx"
	"mera-extractor/internal/versions"
)

// installMx puts a version under root the way the installer leaves it.
func installMx(t *testing.T, root, v string) {
	t.Helper()
	dir := filepath.Join(root, v, "modeler")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "mx"), []byte("#!/bin/sh\n"), 0o755)
}

// withVersionStore gives srv a real MxStore over a temp /opt/mx holding the
// given versions, the fake fetch-mx.sh, and plenty of free disk.
func withVersionStore(t *testing.T, srv *Server, mode string, installed ...string) {
	t.Helper()
	t.Setenv("FAKE_FETCH_MODE", mode)
	root := t.TempDir()
	srv.MxRoot = filepath.Join(root, "mx")
	os.MkdirAll(srv.MxRoot, 0o755)
	for _, v := range installed {
		installMx(t, srv.MxRoot, v)
	}
	script, _ := filepath.Abs("../versions/testdata/fake-fetch-mx.sh")
	srv.MxStore = &versions.MxStore{Root: srv.MxRoot, FetchScript: script,
		Scratch: filepath.Join(root, "scratch"), Timeout: 20 * time.Second}
	srv.Deps.MxListVersions = nil // the real one, over the temp root
	srv.Deps.DiskSpace = func(string) (uint64, uint64, error) { return 100 << 30, 200 << 30, nil }
}

func versionsServer(t *testing.T, mode string, installed ...string) *Server {
	srv := &Server{WorkRoot: t.TempDir(), Auth: testKeys(t)}
	withVersionStore(t, srv, mode, installed...)
	return srv
}

func adminDo(srv *Server, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+testAdminKey)
	w := httptest.NewRecorder()
	srv.Routes().ServeHTTP(w, r)
	return w
}

func acceptedJob(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var b struct{ JobID string }
	json.Unmarshal(w.Body.Bytes(), &b)
	if w.Code != http.StatusAccepted || !strings.HasPrefix(b.JobID, "adm_") || w.Header().Get("Location") != "/admin/jobs/"+b.JobID {
		t.Fatalf("want 202 with a job: %d %s %v", w.Code, w.Body, w.Header())
	}
	return b.JobID
}

func awaitAdminJob(t *testing.T, srv *Server, id string) adminJob {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		j, ok := srv.adminJobs.get(id)
		if !ok {
			t.Fatalf("job %s vanished", id)
		}
		if j.State == "succeeded" || j.State == "failed" {
			return j
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s still %s", id, j.State)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func listVersions(t *testing.T, srv *Server) []versionInfo {
	t.Helper()
	var out []versionInfo
	w := adminDo(srv, http.MethodGet, "/admin/versions", "")
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	return out
}

func TestVersions_InstallThenList(t *testing.T) {
	captureLog(t)
	srv := versionsServer(t, "ok", "11.13.0")
	srv.SeedVersions = []string{"11.13.0"}

	id := acceptedJob(t, adminDo(srv, http.MethodPost, "/admin/versions", `{"version":"11.16.0"}`))
	j := awaitAdminJob(t, srv, id)
	if j.State != "succeeded" || j.Kind != kindMxInstall || j.Target != "11.16.0" {
		t.Fatalf("job = %+v", j)
	}
	if !strings.Contains(strings.Join(j.LogTail, "\n"), "smoke test passed") {
		t.Errorf("logTail = %q", j.LogTail)
	}
	got := listVersions(t, srv)
	if len(got) != 2 || got[1].Version != "11.16.0" || got[1].Validation != "smoke" || got[1].Seed || got[1].InstalledAt == nil || got[1].SizeBytes == 0 {
		t.Errorf("new version: %+v", got)
	}
	// A version from an older image: no .mera.json.
	if got[0].Validation != "none" || !got[0].Seed || got[0].InstalledAt != nil || got[0].SizeBytes == 0 {
		t.Errorf("old version: %+v", got[0])
	}
	if !strings.Contains(adminGet(srv, "/admin/jobs", testAdminKey).Body.String(), id) {
		t.Error("job not in /admin/jobs")
	}
}

func TestVersions_InstallRefusals(t *testing.T) {
	captureLog(t)
	srv := versionsServer(t, "ok", "11.13.0")
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"version":"11.13.0"}`, http.StatusConflict},
		{`{"version":"latest"}`, http.StatusBadRequest},
		{`{"version":"11.13.0/../../etc"}`, http.StatusBadRequest},
		{`{"version":"../11.16.0"}`, http.StatusBadRequest},
		{`{"version":""}`, http.StatusBadRequest},
		{`{"version":"11.16.0","extra":1}`, http.StatusBadRequest},
		{`not json`, http.StatusBadRequest},
	} {
		if w := adminDo(srv, http.MethodPost, "/admin/versions", tc.body); w.Code != tc.want {
			t.Errorf("%s: %d, want %d: %s", tc.body, w.Code, tc.want, w.Body)
		}
	}
	if got := entries(t, srv.MxRoot); strings.Join(got, ",") != "11.13.0" {
		t.Errorf("a refused install touched /opt/mx: %v", got)
	}
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	es, _ := os.ReadDir(dir)
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func TestVersions_DuplicateQueuedInstallIs409(t *testing.T) {
	captureLog(t)
	srv := versionsServer(t, "hang", "11.13.0")
	srv.MxStore.Timeout = 500 * time.Millisecond
	id := acceptedJob(t, adminDo(srv, http.MethodPost, "/admin/versions", `{"version":"11.16.0"}`))
	if w := adminDo(srv, http.MethodPost, "/admin/versions", `{"version":"11.16.0"}`); w.Code != http.StatusConflict {
		t.Errorf("second POST: %d, want 409: %s", w.Code, w.Body)
	}
	if j := awaitAdminJob(t, srv, id); j.State != "failed" || !strings.Contains(j.Error, "timed out") {
		t.Errorf("job = %+v", j)
	}
	if got := strings.Join(entries(t, srv.MxRoot), ","); got != "11.13.0" {
		t.Errorf("after a timed-out install /opt/mx holds %s", got)
	}
	// Finished, so the same version may be tried again.
	srv.MxStore.Timeout = 20 * time.Second
	t.Setenv("FAKE_FETCH_MODE", "ok")
	id = acceptedJob(t, adminDo(srv, http.MethodPost, "/admin/versions", `{"version":"11.16.0"}`))
	if j := awaitAdminJob(t, srv, id); j.State != "succeeded" {
		t.Errorf("retry: %+v", j)
	}
}

func TestVersions_LowDiskIs507(t *testing.T) {
	captureLog(t)
	srv := versionsServer(t, "ok", "11.13.0")
	srv.Deps.DiskSpace = func(p string) (uint64, uint64, error) {
		if p == srv.MxRoot {
			return 1 << 30, 100 << 30, nil
		}
		return 100 << 30, 200 << 30, nil
	}
	w := adminDo(srv, http.MethodPost, "/admin/versions", `{"version":"11.16.0"}`)
	if w.Code != http.StatusInsufficientStorage || !strings.Contains(w.Body.String(), "free space on mx") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestVersions_FailedInstallLeavesNoGhost(t *testing.T) {
	captureLog(t)
	for _, mode := range []string{"fail", "nomx", "crash"} {
		srv := versionsServer(t, mode, "11.13.0")
		id := acceptedJob(t, adminDo(srv, http.MethodPost, "/admin/versions", `{"version":"11.16.0"}`))
		if j := awaitAdminJob(t, srv, id); j.State != "failed" || j.Error == "" {
			t.Errorf("%s: job = %+v", mode, j)
		}
		if got := strings.Join(entries(t, srv.MxRoot), ","); got != "11.13.0" {
			t.Errorf("%s: /opt/mx holds %s", mode, got)
		}
	}
}

// Admin jobs run one at a time, in order.
func TestVersions_OneJobAtATime(t *testing.T) {
	captureLog(t)
	srv := versionsServer(t, "ok", "11.13.0")
	a := acceptedJob(t, adminDo(srv, http.MethodPost, "/admin/versions", `{"version":"11.16.0"}`))
	b := acceptedJob(t, adminDo(srv, http.MethodPost, "/admin/versions", `{"version":"11.17.0"}`))
	ja, jb := awaitAdminJob(t, srv, a), awaitAdminJob(t, srv, b)
	if jb.StartedAt.Before(*ja.FinishedAt) {
		t.Errorf("second job started %s before the first finished %s", jb.StartedAt, ja.FinishedAt)
	}
}

func TestVersions_Remove(t *testing.T) {
	captureLog(t)
	srv := versionsServer(t, "ok", "11.12.0", "11.13.0")
	if w := adminDo(srv, http.MethodDelete, "/admin/versions/11.10.0", ""); w.Code != http.StatusNotFound {
		t.Errorf("not installed: %d", w.Code)
	}
	if w := adminDo(srv, http.MethodDelete, "/admin/versions/..", ""); w.Code == http.StatusAccepted {
		t.Errorf("dot-dot: %d", w.Code)
	}
	id := acceptedJob(t, adminDo(srv, http.MethodDelete, "/admin/versions/11.12.0", ""))
	// Gone at once, before the job has freed the disk.
	if v := listVersions(t, srv); len(v) != 1 || v[0].Version != "11.13.0" {
		t.Errorf("after DELETE: %+v", v)
	}
	if j := awaitAdminJob(t, srv, id); j.State != "succeeded" || j.Kind != kindMxRemove {
		t.Errorf("job = %+v", j)
	}
	if got := strings.Join(entries(t, srv.MxRoot), ","); got != "11.13.0" {
		t.Errorf("/opt/mx holds %s", got)
	}
	w := adminDo(srv, http.MethodDelete, "/admin/versions/11.13.0", "")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "last installed version") {
		t.Errorf("last version: %d %s", w.Code, w.Body)
	}
}

// A run holding a lease on a version blocks its removal until it finishes.
func TestVersions_RemoveWhileInUseIs409(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	withVersionStore(t, h.srv, "ok", "11.12.0", "11.13.0")
	entered, release := make(chan struct{}), make(chan struct{})
	h.srv.Deps.Diff = func(ctx context.Context, bin mx.Binary, a, b, out string) (mx.DiffResult, error) {
		close(entered)
		<-release
		return mx.DiffResult{}, nil
	}
	_, jobID := h.start(reqA)
	<-entered

	if v := listVersions(t, h.srv); v[1].InUse != 1 {
		t.Errorf("inUse = %+v", v)
	}
	w := adminDo(h.srv, http.MethodDelete, "/admin/versions/11.13.0", "")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "in use") {
		t.Errorf("while in use: %d %s", w.Code, w.Body)
	}
	close(release)
	h.await(jobID)
	if v := listVersions(t, h.srv); v[1].InUse != 0 {
		t.Errorf("lease not released: %+v", v)
	}
	acceptedJob(t, adminDo(h.srv, http.MethodDelete, "/admin/versions/11.13.0", ""))
}

// A run that picked a version just before it was removed is told so, rather
// than executing a path that is being renamed away.
func TestLeases_RemovedVersionCannotBeLeased(t *testing.T) {
	var l mxLeases
	if n, err := l.remove("11.13.0", func() error { return nil }); n != 0 || err != nil {
		t.Fatal(n, err)
	}
	if _, err := l.acquire("11.13.0"); err != errVersionRemoved {
		t.Errorf("acquire after remove: %v", err)
	}
	l.installed("11.13.0")
	rel, err := l.acquire("11.13.0")
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := l.remove("11.13.0", func() error { t.Error("renamed while leased"); return nil }); n != 1 {
		t.Errorf("remove while leased: %d", n)
	}
	rel()
	rel() // idempotent
	if l.inUse("11.13.0") != 0 {
		t.Error("count went negative or stuck")
	}
}

func TestVersions_SetValidation(t *testing.T) {
	captureLog(t)
	srv := versionsServer(t, "ok", "11.13.0")
	w := adminDo(srv, http.MethodPost, "/admin/versions/11.13.0/validation", `{"validation":"diff"}`)
	var vi versionInfo
	json.Unmarshal(w.Body.Bytes(), &vi)
	if w.Code != http.StatusOK || vi.Validation != "diff" {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if listVersions(t, srv)[0].Validation != "diff" {
		t.Error("not persisted")
	}
	for path, want := range map[string]int{
		"/admin/versions/11.13.0/validation": http.StatusBadRequest, // "validated" is not a level
		"/admin/versions/11.99.0/validation": http.StatusNotFound,
	} {
		body := `{"validation":"validated"}`
		if want == http.StatusNotFound {
			body = `{"validation":"diff"}`
		}
		if w := adminDo(srv, http.MethodPost, path, body); w.Code != want {
			t.Errorf("%s: %d, want %d", path, w.Code, want)
		}
	}
}

func TestVersions_RoutesNeedTheAdminKey(t *testing.T) {
	captureLog(t)
	srv := versionsServer(t, "ok", "11.13.0")
	srv.Mxcli = &versions.MxcliStore{Root: t.TempDir()}
	for _, rt := range [][2]string{
		{"GET", "/admin/versions"}, {"POST", "/admin/versions"}, {"DELETE", "/admin/versions/11.13.0"},
		{"POST", "/admin/versions/11.13.0/validation"}, {"GET", "/admin/mxcli"}, {"POST", "/admin/mxcli"},
		{"POST", "/admin/mxcli/activate"}, {"DELETE", "/admin/mxcli/v0.35.0"},
	} {
		for key, want := range map[string]int{"": 401, testServiceKey: 403} {
			r := httptest.NewRequest(rt[0], rt[1], strings.NewReader(`{"version":"11.16.0"}`))
			if key != "" {
				r.Header.Set("Authorization", "Bearer "+key)
			}
			w := httptest.NewRecorder()
			srv.Routes().ServeHTTP(w, r)
			if w.Code != want {
				t.Errorf("%s %s key=%v: %d, want %d", rt[0], rt[1], key != "", w.Code, want)
			}
		}
	}
	if got := strings.Join(entries(t, srv.MxRoot), ","); got != "11.13.0" {
		t.Errorf("an unauthorised request changed /opt/mx: %s", got)
	}
}

// fakeMxcliReleases serves one release of a fake mxcli for amd64.
func fakeMxcliReleases(t *testing.T, tag string) string {
	bin := []byte("#!/bin/sh\necho 'mxcli version " + tag + " (2026-12-01T00:00:00Z)'\n")
	sum := sha256.Sum256(bin)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest", "/tags/" + tag:
			json.NewEncoder(w).Encode(map[string]any{"tag_name": tag, "assets": []map[string]any{{
				"name": "mxcli-linux-amd64", "browser_download_url": srv.URL + "/dl",
				"size": len(bin), "digest": "sha256:" + hex.EncodeToString(sum[:])}}})
		case "/dl":
			w.Write(bin)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestMxcli_InstallActivateRemove(t *testing.T) {
	captureLog(t)
	srv := versionsServer(t, "ok", "11.13.0")
	srv.Mxcli = &versions.MxcliStore{Root: t.TempDir(), Releases: fakeMxcliReleases(t, "v0.36.0"), Arch: "amd64"}
	os.MkdirAll(filepath.Join(srv.Mxcli.Root, "v0.35.0"), 0o755)
	os.WriteFile(filepath.Join(srv.Mxcli.Root, "v0.35.0", "mxcli"), nil, 0o755)
	srv.Mxcli.Activate("v0.35.0")

	for body, want := range map[string]int{`{"version":"0.36"}`: 400, `{"version":"v0.36.0/.."}`: 400, `{"version":"v0.35.0"}`: 409} {
		if w := adminDo(srv, http.MethodPost, "/admin/mxcli", body); w.Code != want {
			t.Errorf("%s: %d, want %d", body, w.Code, want)
		}
	}
	id := acceptedJob(t, adminDo(srv, http.MethodPost, "/admin/mxcli", `{"version":"latest"}`))
	if j := awaitAdminJob(t, srv, id); j.State != "succeeded" {
		t.Fatalf("%+v", j)
	}
	var l mxcliList
	json.Unmarshal(adminDo(srv, http.MethodGet, "/admin/mxcli", "").Body.Bytes(), &l)
	if l.Active != "v0.35.0" || strings.Join(l.Installed, ",") != "v0.35.0,v0.36.0" {
		t.Errorf("install must not activate: %+v", l)
	}
	if w := adminDo(srv, http.MethodPost, "/admin/mxcli/activate", `{"version":"v0.99.0"}`); w.Code != http.StatusNotFound {
		t.Errorf("activate unknown: %d", w.Code)
	}
	w := adminDo(srv, http.MethodPost, "/admin/mxcli/activate", `{"version":"v0.36.0"}`)
	json.Unmarshal(w.Body.Bytes(), &l)
	if w.Code != http.StatusOK || l.Active != "v0.36.0" {
		t.Errorf("activate: %d %s", w.Code, w.Body)
	}
	if w := adminDo(srv, http.MethodDelete, "/admin/mxcli/v0.36.0", ""); w.Code != http.StatusConflict {
		t.Errorf("delete active: %d", w.Code)
	}
	if w := adminDo(srv, http.MethodDelete, "/admin/mxcli/v0.35.0", ""); w.Code != http.StatusOK {
		t.Errorf("delete inactive: %d %s", w.Code, w.Body)
	}
	if w := adminDo(srv, http.MethodDelete, "/admin/mxcli/v0.35.0", ""); w.Code != http.StatusNotFound {
		t.Errorf("delete again: %d", w.Code)
	}
}

func TestMxcli_ActivateRefusedWhileExtracting(t *testing.T) {
	captureLog(t)
	h := newHarness(t)
	h.srv.Mxcli = &versions.MxcliStore{Root: t.TempDir()}
	os.MkdirAll(filepath.Join(h.srv.Mxcli.Root, "v0.35.0"), 0o755)
	os.WriteFile(filepath.Join(h.srv.Mxcli.Root, "v0.35.0", "mxcli"), nil, 0o755)
	release, calls, _ := h.blockClone()
	_, id := h.start(reqA)
	h.waitForCalls(calls, 1)
	if w := adminDo(h.srv, http.MethodPost, "/admin/mxcli/activate", `{"version":"v0.35.0"}`); w.Code != http.StatusConflict {
		t.Errorf("while extracting: %d %s", w.Code, w.Body)
	}
	close(release)
	h.await(id)
	if w := adminDo(h.srv, http.MethodPost, "/admin/mxcli/activate", `{"version":"v0.35.0"}`); w.Code != http.StatusOK {
		t.Errorf("when idle: %d %s", w.Code, w.Body)
	}
}

func TestSeed(t *testing.T) {
	captureLog(t)
	srv := versionsServer(t, "ok")
	srv.SeedVersions = ReadSeedList("# comment\n11.13.0\n\n  11.12.0  # trailing\nnot-a-version\n")
	if strings.Join(srv.SeedVersions, ",") != "11.13.0,11.12.0,not-a-version" {
		t.Fatalf("seed list = %q", srv.SeedVersions)
	}
	srv.Mxcli = &versions.MxcliStore{Root: t.TempDir(), Releases: fakeMxcliReleases(t, "v0.36.0"), Arch: "amd64"}
	srv.Seed("latest")

	jobs := srv.adminJobs.list()
	if len(jobs) != 3 || jobs[2].Kind != kindMxcliInstall {
		t.Fatalf("queued %+v (mxcli first, then one per valid seed line)", jobs)
	}
	for _, j := range jobs {
		if got := awaitAdminJob(t, srv, j.ID); got.State != "succeeded" {
			t.Errorf("%+v", got)
		}
	}
	if v := listVersions(t, srv); len(v) != 2 || !v[0].Seed {
		t.Errorf("versions after seeding: %+v", v)
	}
	if a, _ := srv.Mxcli.Active(); a != "v0.36.0" {
		t.Errorf("seeded mxcli not activated: %q", a)
	}
	// A second start with everything in place queues nothing.
	srv.Seed("latest")
	if n := len(srv.adminJobs.list()); n != 3 {
		t.Errorf("reseeded: %d jobs", n)
	}
}

// mxcli builds present but none active (killed between install and
// activate): the newest is activated at startup, no download.
func TestSeed_ActivatesNewestWhenNoneActive(t *testing.T) {
	captureLog(t)
	srv := &Server{Mxcli: &versions.MxcliStore{Root: t.TempDir()}}
	for _, v := range []string{"v0.9.0", "v0.35.0"} {
		os.MkdirAll(filepath.Join(srv.Mxcli.Root, v), 0o755)
		os.WriteFile(filepath.Join(srv.Mxcli.Root, v, "mxcli"), nil, 0o755)
	}
	srv.Seed("latest")
	if a, _ := srv.Mxcli.Active(); a != "v0.35.0" {
		t.Errorf("active = %q", a)
	}
	if n := len(srv.adminJobs.list()); n != 0 {
		t.Errorf("%d jobs queued", n)
	}
}
