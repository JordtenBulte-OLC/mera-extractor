// internal/api/admin_test.go
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mera-extractor/internal/gitops"
	"mera-extractor/internal/logrotate"
	"mera-extractor/internal/mx"
)

// adminServer is a Server with real static keys, a real log directory (via a
// real logrotate.Writer, so Owns is the production rule) and faked tools.
func adminServer(t *testing.T) (*Server, string) {
	t.Helper()
	root := t.TempDir()
	logDir := filepath.Join(root, "logs")
	w, err := logrotate.New(filepath.Join(logDir, "extractor.log"), 0)
	if err != nil {
		t.Fatal(err)
	}
	mxRoot := filepath.Join(root, "mx")
	os.MkdirAll(filepath.Join(mxRoot, "11.13.0", "modeler"), 0o755)
	os.WriteFile(filepath.Join(mxRoot, "11.13.0", "modeler", "mx"), make([]byte, 1000), 0o755)
	srv := &Server{
		WorkRoot: root, MxRoot: mxRoot, Auth: testKeys(t), Logs: w,
		Version: "abc123", StartedAt: time.Now().Add(-time.Minute),
		MinFreeBytes: 1, // no low-space warning unless a test asks for one
		Deps: Deps{
			MxListVersions: func(string) ([]mx.Binary, error) { return []mx.Binary{{Version: "11.13.0"}}, nil },
			MxcliVersion:   func(context.Context) (string, error) { return "v0.35.0", nil },
		},
	}
	return srv, logDir
}

func writeLog(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func adminGet(srv *Server, path, key string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	w := httptest.NewRecorder()
	srv.Routes().ServeHTTP(w, r)
	return w
}

func TestAdmin_EveryRouteNeedsTheAdminKey(t *testing.T) {
	captureLog(t)
	srv, logDir := adminServer(t)
	writeLog(t, logDir, "extractor-2026-12-06.log", "a line\n")
	job, _ := srv.adminJobs.addUnlessActive("mx-install", "11.16.0", time.Now(), nil)

	for _, path := range []string{
		"/admin/status",
		"/admin/jobs",
		"/admin/jobs/" + job.ID,
		"/admin/logs?file=extractor-2026-12-06.log",
		"/admin/logs/files",
		"/admin/logs/files/extractor-2026-12-06.log",
	} {
		for _, tc := range []struct {
			who  string
			key  string
			want int
		}{
			{"no key", "", http.StatusUnauthorized},
			{"service key", testServiceKey, http.StatusForbidden},
			{"admin key", testAdminKey, http.StatusOK},
		} {
			if w := adminGet(srv, path, tc.key); w.Code != tc.want {
				t.Errorf("%s with %s: %d, want %d: %s", path, tc.who, w.Code, tc.want, w.Body)
			}
		}
	}
}

// Nothing outside the log directory is ever served, however the name is
// dressed up. A secret sits next to the log dir to catch a slip.
func TestAdmin_LogFileNamesCannotEscape(t *testing.T) {
	captureLog(t)
	srv, logDir := adminServer(t)
	writeLog(t, logDir, "extractor-2026-12-06.log", "ok\n")
	secret := "SECRET-OUTSIDE-THE-LOG-DIR"
	writeLog(t, filepath.Dir(logDir), "environ", secret)
	writeLog(t, logDir, "notes.txt", secret) // in the dir, but not a log file

	for _, path := range []string{
		"/admin/logs?file=../x",
		"/admin/logs?file=../environ",
		"/admin/logs?file=extractor-2026-12-06.log/../../etc/passwd",
		"/admin/logs?file=%2e%2e%2fenviron",
		"/admin/logs?file=notes.txt",
		"/admin/logs?file=/etc/passwd",
		"/admin/logs/files/..%2fenviron",
		"/admin/logs/files/%2e%2e%2fenviron",
		"/admin/logs/files/notes.txt",
		"/admin/logs/files/extractor-2026-12-06.log%2f..%2f..%2fenviron",
	} {
		w := adminGet(srv, path, testAdminKey)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400: %s", path, w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), secret) {
			t.Fatalf("%s served a file outside the log files", path)
		}
	}
	// "%2e%2e" as a whole path segment is cleaned by the mux into a redirect
	// before any handler runs; it must not serve anything either.
	if w := adminGet(srv, "/admin/logs/files/%2e%2e/environ", testAdminKey); w.Code == http.StatusOK || strings.Contains(w.Body.String(), secret) {
		t.Errorf("dot-dot segment: %d %s", w.Code, w.Body)
	}
	// A well-formed name that does not exist is a 404, not a 400.
	if w := adminGet(srv, "/admin/logs/files/extractor-2020-01-01.log", testAdminKey); w.Code != http.StatusNotFound {
		t.Errorf("missing log file: %d, want 404", w.Code)
	}
}

func getTail(t *testing.T, srv *Server, query string) (int, logTail) {
	t.Helper()
	w := adminGet(srv, "/admin/logs?"+query, testAdminKey)
	var lt logTail
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &lt); err != nil {
			t.Fatal(err)
		}
	}
	return w.Code, lt
}

func TestAdmin_LogLinesParameter(t *testing.T) {
	captureLog(t)
	srv, logDir := adminServer(t)
	var b strings.Builder
	for i := 1; i <= 6000; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	writeLog(t, logDir, "extractor-2026-12-06.log", b.String())
	f := "file=extractor-2026-12-06.log"

	for _, bad := range []string{"0", "-1", "abc", "1.5"} {
		if code, _ := getTail(t, srv, f+"&lines="+bad); code != http.StatusBadRequest {
			t.Errorf("lines=%s: %d, want 400", bad, code)
		}
	}
	// Decided: above the max is clamped, not refused.
	code, lt := getTail(t, srv, f+"&lines=999999")
	if code != http.StatusOK || len(lt.Lines) != logLinesMax || !lt.Truncated {
		t.Errorf("lines=999999: %d, %d lines, truncated=%v", code, len(lt.Lines), lt.Truncated)
	}
	if lt.Lines[len(lt.Lines)-1] != "line 6000" || lt.Lines[0] != "line 1001" {
		t.Errorf("wrong window: first %q, last %q", lt.Lines[0], lt.Lines[len(lt.Lines)-1])
	}
	_, lt = getTail(t, srv, f)
	if len(lt.Lines) != logLinesDefault {
		t.Errorf("default: %d lines, want %d", len(lt.Lines), logLinesDefault)
	}
	_, lt = getTail(t, srv, f+"&lines=6000")
	if len(lt.Lines) != logLinesMax {
		t.Errorf("6000 is clamped too: got %d", len(lt.Lines))
	}
}

func TestAdmin_TailEdgeCases(t *testing.T) {
	captureLog(t)
	srv, logDir := adminServer(t)
	cases := []struct {
		name, content string
		lines         int
		want          []string
		truncated     bool
	}{
		{"empty file", "", 10, []string{}, false},
		{"incomplete last line is kept", "one\ntwo\nthr", 10, []string{"one", "two", "thr"}, false},
		{"exact count", "a\nb\nc\n", 3, []string{"a", "b", "c"}, false},
		{"fewer than asked", "a\nb\n", 5, []string{"a", "b"}, false},
		{"more than asked", "a\nb\nc\n", 2, []string{"b", "c"}, true},
		{"crlf", "a\r\nb\r\n", 5, []string{"a", "b"}, false},
		{"single line, no newline", "only", 5, []string{"only"}, false},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := fmt.Sprintf("extractor-2026-12-06.%d.log", i+1)
			writeLog(t, logDir, name, tc.content)
			code, lt := getTail(t, srv, fmt.Sprintf("file=%s&lines=%d", name, tc.lines))
			if code != http.StatusOK {
				t.Fatalf("status %d", code)
			}
			if strings.Join(lt.Lines, "|") != strings.Join(tc.want, "|") || lt.Truncated != tc.truncated {
				t.Errorf("got %q truncated=%v, want %q truncated=%v", lt.Lines, lt.Truncated, tc.want, tc.truncated)
			}
		})
	}
}

// Lines longer than a read chunk, and lines straddling chunk boundaries,
// come back whole and in order: compared with a plain split of the file.
func TestAdmin_TailAcrossChunkBoundaries(t *testing.T) {
	captureLog(t)
	srv, logDir := adminServer(t)
	var all []string
	var b strings.Builder
	for i := 0; i < 400; i++ {
		l := fmt.Sprintf("rid=r%d %s", i, strings.Repeat("x", (i*977)%(tailChunk/3)))
		if i == 200 {
			l = "huge " + strings.Repeat("y", 3*tailChunk) // longer than a chunk
		}
		all = append(all, l)
		b.WriteString(l + "\n")
	}
	writeLog(t, logDir, "extractor-2026-12-06.log", b.String())

	for _, n := range []int{1, 7, 199, 201, 400} {
		_, lt := getTail(t, srv, fmt.Sprintf("file=extractor-2026-12-06.log&lines=%d", n))
		want := all[len(all)-n:]
		if strings.Join(lt.Lines, "\n") != strings.Join(want, "\n") {
			t.Errorf("lines=%d: tail differs from the file's last %d lines", n, n)
		}
	}
}

func TestAdmin_TailFilters(t *testing.T) {
	captureLog(t)
	srv, logDir := adminServer(t)
	writeLog(t, logDir, "extractor-2026-12-06.log", strings.Join([]string{
		"http rid=abc → POST /extract",
		"http rid=abcdef → GET /health",
		"http rid=abc extract done status=200",
		"http rid=zzz extract error: 502: boom",
		"",
	}, "\n"))
	f := "file=extractor-2026-12-06.log"

	_, lt := getTail(t, srv, f+"&rid=abc")
	if len(lt.Lines) != 2 || strings.Contains(strings.Join(lt.Lines, ""), "abcdef") {
		t.Errorf("rid=abc: %q (must not match rid=abcdef)", lt.Lines)
	}
	_, lt = getTail(t, srv, f+"&contains=status=")
	if len(lt.Lines) != 1 {
		t.Errorf("contains: %q", lt.Lines)
	}
	// contains is plain text, never a pattern.
	_, lt = getTail(t, srv, f+"&contains=.*")
	if len(lt.Lines) != 0 {
		t.Errorf("contains=.* matched %q", lt.Lines)
	}
	if code, _ := getTail(t, srv, f+"&rid=bad%20id"); code != http.StatusBadRequest {
		t.Errorf("bad rid: %d, want 400", code)
	}
	if code, _ := getTail(t, srv, f+"&contains="+strings.Repeat("x", logContainsMax+1)); code != http.StatusBadRequest {
		t.Errorf("long contains: %d, want 400", code)
	}
}

// Without file=, the tail is of the file being written.
func TestAdmin_TailDefaultsToTheCurrentFile(t *testing.T) {
	captureLog(t)
	srv, logDir := adminServer(t)
	writeLog(t, logDir, "extractor-2026-12-01.log", "old\n")
	w := srv.Logs.(*logrotate.Writer)
	w.Write([]byte("current line\n"))
	defer w.Close()

	_, lt := getTail(t, srv, "")
	if lt.File != w.Current() || len(lt.Lines) != 1 || lt.Lines[0] != "current line" {
		t.Errorf("default tail = %+v", lt)
	}
}

func TestAdmin_LogFilesListAndDownload(t *testing.T) {
	captureLog(t)
	srv, logDir := adminServer(t)
	writeLog(t, logDir, "extractor-2026-12-05.log", "older\n")
	writeLog(t, logDir, "extractor-2026-12-06.log", "newer\n")
	writeLog(t, logDir, "notes.txt", "not a log")
	old := time.Now().Add(-time.Hour)
	os.Chtimes(filepath.Join(logDir, "extractor-2026-12-05.log"), old, old)

	w := adminGet(srv, "/admin/logs/files", testAdminKey)
	var files []logFileInfo
	json.Unmarshal(w.Body.Bytes(), &files)
	if len(files) != 2 || files[0].Name != "extractor-2026-12-06.log" || files[0].SizeBytes != 6 {
		t.Errorf("files = %+v", files)
	}

	w = adminGet(srv, "/admin/logs/files/extractor-2026-12-05.log", testAdminKey)
	if w.Body.String() != "older\n" ||
		w.Header().Get("Content-Disposition") != `attachment; filename="extractor-2026-12-05.log"` ||
		!strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Errorf("download: %d %q %v", w.Code, w.Body, w.Header())
	}
}

func TestAdmin_LogsWithoutFileLoggingAre404(t *testing.T) {
	captureLog(t)
	srv, _ := adminServer(t)
	srv.Logs = nil
	for _, p := range []string{"/admin/logs", "/admin/logs/files", "/admin/logs/files/extractor-2026-12-06.log"} {
		if w := adminGet(srv, p, testAdminKey); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", p, w.Code)
		}
	}
	// Status still answers, just without the logs disk entry.
	if w := adminGet(srv, "/admin/status", testAdminKey); w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"logs"`) {
		t.Errorf("status without logs: %d %s", w.Code, w.Body)
	}
}

func TestAdmin_Status(t *testing.T) {
	captureLog(t)
	srv, logDir := adminServer(t)
	writeLog(t, logDir, "extractor-2026-12-06.log", "12345\n")

	w := adminGet(srv, "/admin/status", testAdminKey)
	var st adminStatus
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Status != "ok" || len(st.Warnings) != 0 {
		t.Errorf("status = %s, warnings %v", st.Status, st.Warnings)
	}
	if st.Extractor.Version != "abc123" || st.Extractor.UptimeSec < 59 {
		t.Errorf("extractor = %+v", st.Extractor)
	}
	if st.Mxcli.Active != "v0.35.0" || len(st.MxVersion) != 1 {
		t.Errorf("mxcli %+v, mx %v", st.Mxcli, st.MxVersion)
	}
	mxd := st.Disk["mx"]
	if mxd == nil || mxd.FreeBytes == nil || mxd.TotalBytes == nil || mxd.UsedBytes == nil || *mxd.UsedBytes != 1000 {
		t.Errorf("disk.mx = %+v", mxd)
	}
	if l := st.Disk["logs"]; l == nil || l.UsedBytes == nil || *l.UsedBytes != 6 {
		t.Errorf("disk.logs = %+v", l)
	}
	// The keys MERA's import mapping expects, present even at zero.
	for _, k := range []string{`"extractRunning":0`, `"extractQueued":0`, `"adminRunning":0`, `"warnings":[]`} {
		if !strings.Contains(w.Body.String(), k) {
			t.Errorf("status body lacks %s: %s", k, w.Body)
		}
	}
}

func TestAdmin_StatusWarnsOnLowDisk(t *testing.T) {
	captureLog(t)
	srv, _ := adminServer(t)
	srv.MinFreeBytes = 1 << 62 // more than any disk has free
	w := adminGet(srv, "/admin/status", testAdminKey)
	var st adminStatus
	json.Unmarshal(w.Body.Bytes(), &st)
	if st.Status != "degraded" || !strings.Contains(strings.Join(st.Warnings, "\n"), "low disk space on work") ||
		!strings.Contains(strings.Join(st.Warnings, "\n"), "low disk space on mx") {
		t.Errorf("status %s, warnings %v", st.Status, st.Warnings)
	}
}

// The mx tree is walked at most once a minute.
func TestAdmin_MxUsageIsCached(t *testing.T) {
	captureLog(t)
	srv, _ := adminServer(t)
	clock := newFakeClock()
	srv.Clock = clock.now
	used := func() int64 {
		var st adminStatus
		json.Unmarshal(adminGet(srv, "/admin/status", testAdminKey).Body.Bytes(), &st)
		return *st.Disk["mx"].UsedBytes
	}
	first := used()
	os.WriteFile(filepath.Join(srv.MxRoot, "11.13.0", "extra"), make([]byte, 500), 0o644)
	clock.advance(59 * time.Second)
	if got := used(); got != first {
		t.Errorf("within the TTL: %d, want the cached %d", got, first)
	}
	clock.advance(2 * time.Second)
	if got := used(); got != first+500 {
		t.Errorf("after the TTL: %d, want %d", got, first+500)
	}
}

func TestAdmin_JobStore(t *testing.T) {
	captureLog(t)
	srv, _ := adminServer(t)
	now := time.Now()
	running, _ := srv.adminJobs.addUnlessActive("mx-install", "11.16.0", now, nil)
	running.State = "running"
	for i := range adminJobsKept + 10 {
		j, _ := srv.adminJobs.addUnlessActive("mx-remove", fmt.Sprintf("11.%d.0", i), now, nil)
		j.State = "succeeded"
	}

	var jobs []adminJob
	json.Unmarshal(adminGet(srv, "/admin/jobs", testAdminKey).Body.Bytes(), &jobs)
	if len(jobs) != adminJobsKept {
		t.Errorf("%d jobs kept, want %d", len(jobs), adminJobsKept)
	}
	if jobs[0].Target != fmt.Sprintf("11.%d.0", adminJobsKept+9) {
		t.Errorf("not newest first: %s", jobs[0].Target)
	}
	if jobs[len(jobs)-1].ID != running.ID {
		t.Error("a running job was dropped to make room")
	}
	var one adminJob
	w := adminGet(srv, "/admin/jobs/"+running.ID, testAdminKey)
	json.Unmarshal(w.Body.Bytes(), &one)
	if one.State != "running" || one.LogTail == nil || !strings.Contains(w.Body.String(), `"logTail":[]`) {
		t.Errorf("job = %s", w.Body)
	}
	if w := adminGet(srv, "/admin/jobs/adm_nope", testAdminKey); w.Code != http.StatusNotFound {
		t.Errorf("unknown job: %d", w.Code)
	}
	var st adminStatus
	json.Unmarshal(adminGet(srv, "/admin/status", testAdminKey).Body.Bytes(), &st)
	if st.Jobs.AdminRunning != 1 {
		t.Errorf("adminRunning = %d", st.Jobs.AdminRunning)
	}
}

// Redaction check (MERA-stage9.md Phase 4): logs are about to be readable
// over HTTP. A full /extract, succeeding and failing, with a recognisable PAT
// and API key, must leave neither anywhere in the log. If this fails, fix the
// log call site, never filter /admin/logs.
func TestAdmin_LogsNeverHoldThePATOrTheKey(t *testing.T) {
	const pat = "PATSECRET-0123456789abcdef"
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail=%v", fail), func(t *testing.T) {
			buf := captureLog(t)
			h := newHarness(t)
			h.srv.Auth = testKeys(t)
			if fail {
				h.srv.Deps.CloneBoth = func(context.Context, string, gitops.CloneBothRequest) (gitops.CloneBothResult, error) {
					return gitops.CloneBothResult{}, fmt.Errorf("git fetch failed for user pat")
				}
			}
			h.setDiff(mx.UnitDifference{Type: "Microflows$Microflow", ID: "id-1", Change: "Modified"})

			body := `{"requestId":"r","repoUrl":"https://pat:` + pat + `@git.example/x.git","username":"pat","pat":"` + pat + `","baseSha":"aaaaaaa","headSha":"bbbbbbb"}`
			send := func(method, path, body string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				r.Header.Set("Authorization", "Bearer "+testServiceKey)
				w := httptest.NewRecorder()
				h.srv.Routes().ServeHTTP(w, r)
				return w
			}
			w := send(http.MethodPost, "/extract", body)
			var acc extractAccepted
			json.Unmarshal(w.Body.Bytes(), &acc)
			deadline := time.Now().Add(5 * time.Second)
			for {
				var st jobStatus
				json.Unmarshal(send(http.MethodGet, acc.StatusURL, "").Body.Bytes(), &st)
				if st.State != "running" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("job never finished")
				}
				time.Sleep(time.Millisecond)
			}
			// Wrong keys too: a rejected request must not log what it sent.
			r := httptest.NewRequest(http.MethodGet, "/admin/logs", nil)
			r.Header.Set("Authorization", "Bearer "+testServiceKey+"-typo")
			h.srv.Routes().ServeHTTP(httptest.NewRecorder(), r)

			out := buf.String()
			for _, secret := range []string{pat, testServiceKey, testAdminKey} {
				for i := 0; i+12 <= len(secret); i += 4 {
					if strings.Contains(out, secret[i:i+12]) {
						t.Fatalf("log contains part of a secret (%q):\n%s", secret[i:i+12], out)
					}
				}
			}
			if !strings.Contains(out, "extract done") {
				t.Errorf("the run did not log at all; the check proves nothing:\n%s", out)
			}
		})
	}
}
