// internal/api/auth_test.go
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"mera-extractor/internal/auth"
	"mera-extractor/internal/gitops"
	"mera-extractor/internal/mx"
)

// Recognisable, so a leak into a log or body is easy to find.
var (
	testServiceKey = "SERVICEKEY-" + strings.Repeat("s", 40)
	testAdminKey   = "ADMINKEY-" + strings.Repeat("a", 40)
)

func testKeys(t *testing.T) auth.Authenticator {
	t.Helper()
	k, err := auth.NewStaticKeys([]byte(testServiceKey), []byte(testAdminKey))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// authHarness is the /extract harness with real static keys, plus a count of
// how often the handler got as far as cloning.
func authHarness(t *testing.T) (*harness, *atomic.Int32) {
	h := newHarness(t)
	h.srv.Auth = testKeys(t)
	var clones atomic.Int32
	orig := h.srv.Deps.CloneBoth
	h.srv.Deps.CloneBoth = func(ctx context.Context, root string, req gitops.CloneBothRequest) (gitops.CloneBothResult, error) {
		clones.Add(1)
		return orig(ctx, root, req)
	}
	return h, &clones
}

const extractBody = `{"repoUrl":"https://git.example/x.git","baseSha":"aaaaaaa","headSha":"bbbbbbb"}`

func TestAuth_ExtractMatrix(t *testing.T) {
	cases := []struct {
		name   string
		header string
		status int
	}{
		{"no header", "", http.StatusUnauthorized},
		{"basic scheme", "Basic " + testServiceKey, http.StatusUnauthorized},
		{"bearer, empty key", "Bearer ", http.StatusUnauthorized},
		{"wrong key", "Bearer " + strings.Repeat("w", 50), http.StatusUnauthorized},
		{"admin key on an extract route", "Bearer " + testAdminKey, http.StatusForbidden},
		{"service key", "Bearer " + testServiceKey, http.StatusAccepted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			captureLog(t)
			h, clones := authHarness(t)
			r := httptest.NewRequest(http.MethodPost, "/extract", strings.NewReader(extractBody))
			if tc.header != "" {
				r.Header.Set("Authorization", tc.header)
			}
			w := httptest.NewRecorder()
			h.srv.Routes().ServeHTTP(w, r)

			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d\n%s", w.Code, tc.status, w.Body)
			}
			if tc.status == http.StatusAccepted {
				var acc extractAccepted
				json.Unmarshal(w.Body.Bytes(), &acc)
				// This test is about the POST; the poll's own auth is
				// TestJobs_PollNeedsTheServiceKey. await sends no key.
				h.srv.Auth = auth.AllowAll()
				h.await(acc.JobID)
				if clones.Load() != 1 {
					t.Errorf("CloneBoth called %d times, want 1", clones.Load())
				}
				return
			}
			if clones.Load() != 0 {
				t.Error("a rejected request reached the handler")
			}
			gotWWW := w.Header().Get("WWW-Authenticate")
			if tc.status == http.StatusUnauthorized && gotWWW != "Bearer" {
				t.Errorf("WWW-Authenticate = %q, want Bearer", gotWWW)
			}
			if tc.status == http.StatusForbidden && gotWWW != "" {
				t.Errorf("403 carries WWW-Authenticate %q", gotWWW)
			}
			// The existing error shape, and nothing that hints at which key
			// was expected.
			var body map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body) != 1 || body["error"] == "" {
				t.Errorf("body = %s, want {\"error\": …} only", w.Body)
			}
			if b := strings.ToLower(w.Body.String()); strings.Contains(b, "admin") || strings.Contains(b, "key") || strings.Contains(b, "scope") {
				t.Errorf("error body hints at the expected key: %s", w.Body)
			}
		})
	}
}

func TestAuth_HealthWithoutKeyIsStatusOnly(t *testing.T) {
	captureLog(t)
	srv := healthServer("/opt/mx", []mx.Binary{{Version: "11.13.0"}}, nil, "v0.35.0", nil)
	srv.Auth = testKeys(t)

	w := httptest.NewRecorder()
	srv.Routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body) != 1 || body["status"] != "ok" {
		t.Errorf("keyless /health = %s, want exactly {\"status\":\"ok\"}", w.Body)
	}
}

// Degraded still shows without a key: the Docker healthcheck depends on it.
func TestAuth_HealthWithoutKeyStillDegrades(t *testing.T) {
	captureLog(t)
	srv := healthServer("/opt/mx", nil, nil, "v0.35.0", nil)
	srv.Auth = testKeys(t)
	w := httptest.NewRecorder()
	srv.Routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	if strings.TrimSpace(w.Body.String()) != `{"status":"degraded"}` {
		t.Errorf("body = %s", w.Body)
	}
}

func TestAuth_HealthWithKey(t *testing.T) {
	cases := []struct {
		name   string
		key    string
		status int
		full   bool
	}{
		{"service key", testServiceKey, http.StatusOK, true},
		{"admin key", testAdminKey, http.StatusOK, true},
		{"wrong key", strings.Repeat("w", 50), http.StatusUnauthorized, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			captureLog(t)
			srv := healthServer("/opt/mx", []mx.Binary{{Version: "11.13.0"}}, nil, "v0.35.0", nil)
			srv.Auth = testKeys(t)
			r := httptest.NewRequest(http.MethodGet, "/health", nil)
			r.Header.Set("Authorization", "Bearer "+tc.key)
			w := httptest.NewRecorder()
			srv.Routes().ServeHTTP(w, r)

			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d", w.Code, tc.status)
			}
			if got := strings.Contains(w.Body.String(), `"mxVersions":["11.13.0"]`); got != tc.full {
				t.Errorf("full body = %v, want %v: %s", got, tc.full, w.Body)
			}
		})
	}
}

// A Server with no authenticator fails closed: protected routes refuse every
// key, and /health still answers keyless with its status.
func TestAuth_NilAuthFailsClosed(t *testing.T) {
	captureLog(t)
	h, clones := authHarness(t)
	h.srv.Auth = nil

	for _, header := range []string{"", "Bearer " + testServiceKey} {
		r := httptest.NewRequest(http.MethodPost, "/extract", strings.NewReader(extractBody))
		if header != "" {
			r.Header.Set("Authorization", header)
		}
		w := httptest.NewRecorder()
		h.srv.Routes().ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("header %q: status = %d, want 401", header, w.Code)
		}
	}
	if clones.Load() != 0 {
		t.Error("nil Auth let a request through")
	}

	srv := healthServer("/opt/mx", []mx.Binary{{Version: "11.13.0"}}, nil, "v0", nil)
	srv.Auth = nil
	w := httptest.NewRecorder()
	srv.Routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"status":"ok"}` {
		t.Errorf("keyless /health on nil Auth = %d %s", w.Code, w.Body)
	}
}

// The access log says what happened to each request and never holds any part
// of a key, whether the request was rejected or let through.
func TestAuth_AccessLogRecordsOutcomeNeverKey(t *testing.T) {
	cases := []struct {
		name, header, want string
	}{
		{"missing", "", "auth=missing"},
		{"invalid, near-miss key", "Bearer " + testServiceKey + "x", "auth=invalid"},
		{"forbidden", "Bearer " + testAdminKey, "auth=forbidden scope=extract"},
		{"ok", "Bearer " + testServiceKey, "auth=ok scope=extract"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureLog(t)
			h, _ := authHarness(t)
			r := httptest.NewRequest(http.MethodPost, "/extract", strings.NewReader(extractBody))
			if tc.header != "" {
				r.Header.Set("Authorization", tc.header)
			}
			h.srv.Routes().ServeHTTP(httptest.NewRecorder(), r)

			out := buf.String()
			if !strings.Contains(out, "← POST /extract") || !strings.Contains(out, tc.want) {
				t.Errorf("log missing %q on the ← line:\n%s", tc.want, out)
			}
			// Any 12-byte window of either key counts as a leak.
			for _, key := range []string{testServiceKey, testAdminKey} {
				for i := 0; i+12 <= len(key); i += 6 {
					if strings.Contains(out, key[i:i+12]) {
						t.Fatalf("log contains part of a key (%q):\n%s", key[i:i+12], out)
					}
				}
			}
			if strings.Contains(out, "Bearer") {
				t.Errorf("log contains the Authorization header:\n%s", out)
			}
		})
	}
}

func TestAuth_DisabledIsLabelled(t *testing.T) {
	buf := captureLog(t)
	h, _ := authHarness(t)
	h.srv.Auth = auth.AllowAll()
	h.srv.Routes().ServeHTTP(httptest.NewRecorder(),
		httptest.NewRequest(http.MethodPost, "/extract", strings.NewReader(extractBody)))
	if !strings.Contains(buf.String(), "auth=disabled scope=extract") {
		t.Errorf("log does not say auth is disabled:\n%s", buf)
	}
}

func TestAuth_CFConnectingIPOnlyWhenTrusted(t *testing.T) {
	cases := []struct {
		name   string
		trust  bool
		header string
		auth   string
		want   string // "" = no cfip field at all
	}{
		{"trusted, 401", true, "203.0.113.7", "", "cfip=203.0.113.7"},
		{"trusted, 403", true, "2001:db8::1", "Bearer " + testAdminKey, "cfip=2001:db8::1"},
		{"trusted, not an IP", true, "1.2.3.4 evil=1", "", "cfip=invalid"},
		{"trusted, but request succeeded", true, "203.0.113.7", "Bearer " + testServiceKey, ""},
		{"not trusted", false, "203.0.113.7", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureLog(t)
			h, _ := authHarness(t)
			h.srv.TrustCF = tc.trust
			r := httptest.NewRequest(http.MethodPost, "/extract", strings.NewReader(extractBody))
			r.Header.Set("CF-Connecting-IP", tc.header)
			if tc.auth != "" {
				r.Header.Set("Authorization", tc.auth)
			}
			h.srv.Routes().ServeHTTP(httptest.NewRecorder(), r)
			out := buf.String()
			if tc.want == "" {
				if strings.Contains(out, "cfip=") {
					t.Errorf("unexpected cfip:\n%s", out)
				}
				return
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("log missing %q:\n%s", tc.want, out)
			}
			if strings.Contains(out, "evil") {
				t.Errorf("raw header value reached the log:\n%s", out)
			}
		})
	}
}
