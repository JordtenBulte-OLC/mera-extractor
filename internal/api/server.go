// internal/api/server.go
package api

import (
	"net/http"
	"sync"
	"time"

	"mera-extractor/internal/auth"
	"mera-extractor/internal/versions"
	"mera-extractor/internal/workspace"
)

type Server struct {
	WorkRoot string
	MxRoot   string
	Deps     Deps // ← new. Zero value means "use the real tools".

	// Workspace, when set, heartbeats each in-flight /extract clone dir so
	// the workspace janitor never reaps one a slow request is still using.
	// Nil is valid — Manager.Track is nil-safe — so every existing
	// &Server{...} in the tests keeps working with no change.
	Workspace *workspace.Manager

	// Auth decides which scopes a request carries (see auth.go). Nil fails
	// closed: every protected route answers 401 and /health gives only its
	// status. main sets it from auth.Load; tests that are not about
	// authentication set auth.AllowAll().
	Auth auth.Authenticator

	// TrustCF: log CF-Connecting-IP on 401/403. Only behind Cloudflare.
	TrustCF bool

	// Async /extract (jobs.go). Zero means the default for each:
	// MERA_JOB_ABANDON_AFTER (5m), MERA_JOB_TTL (30m), MERA_MAX_JOBS (2).
	JobAbandonAfter time.Duration
	JobTTL          time.Duration
	MaxJobs         int
	// Clock, when set, replaces time.Now for job expiry. Tests only.
	Clock func() time.Time

	jobs extractJobs

	// Admin endpoints (adminstatus.go, adminjobs.go, adminlogs.go).
	// Logs is the rotating log writer, nil when MERA_LOG_FILE is unset.
	Logs         LogFiles
	Version      string    // git SHA via -ldflags; "unknown" when empty
	StartedAt    time.Time // for uptime
	MinFreeBytes int64     // MERA_MIN_FREE_BYTES; 0 means DefaultMinFreeBytes

	adminJobs  adminJobStore
	adminOnce  sync.Once
	adminQueue chan queuedAdmin
	mxUsage    usageCache

	// Version management (adminversions.go, stage 9 Phase 5). Nil MxStore or
	// Mxcli: those endpoints answer 404 and nothing is seeded.
	MxStore *versions.MxStore
	Mxcli   *versions.MxcliStore
	// SeedVersions is mx-versions.txt: installed at startup when /opt/mx is
	// empty, and flagged "seed" in GET /admin/versions.
	SeedVersions []string

	mxLeases mxLeases
	mxSizes  sync.Map // version → int64, for versions without a size in .mera.json

	// inflight collapses identical concurrent /extract requests; see
	// inflight.go. Unexported and zero-value ready, so construction sites
	// are unaffected.
	inflight extractFlights
}

func NewServer(workRoot, mxRoot string) *Server {
	return &Server{WorkRoot: workRoot, MxRoot: mxRoot}
}

// Routes returns the full handler, access logging included. See accesslog.go.
//
// Every route names its own scope here; see auth.go for why there is no
// global auth middleware. A new route without requireScope is open.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /health", s.optionalAuth(s.handleHealth))
	mux.Handle("POST /extract", s.requireScope(auth.ScopeExtract, s.handleExtract))
	mux.Handle("GET /extract/{jobId}", s.requireScope(auth.ScopeExtract, s.handleExtractPoll))

	mux.Handle("GET /admin/status", s.requireScope(auth.ScopeAdmin, s.handleAdminStatus))
	mux.Handle("GET /admin/jobs", s.requireScope(auth.ScopeAdmin, s.handleAdminJobs))
	mux.Handle("GET /admin/jobs/{id}", s.requireScope(auth.ScopeAdmin, s.handleAdminJob))
	mux.Handle("GET /admin/logs", s.requireScope(auth.ScopeAdmin, s.handleAdminLogs))
	mux.Handle("GET /admin/logs/files", s.requireScope(auth.ScopeAdmin, s.handleAdminLogFiles))
	mux.Handle("GET /admin/logs/files/{name}", s.requireScope(auth.ScopeAdmin, s.handleAdminLogFile))

	mux.Handle("GET /admin/versions", s.requireScope(auth.ScopeAdmin, s.handleListVersions))
	mux.Handle("POST /admin/versions", s.requireScope(auth.ScopeAdmin, s.handleInstallVersion))
	mux.Handle("DELETE /admin/versions/{v}", s.requireScope(auth.ScopeAdmin, s.handleRemoveVersion))
	mux.Handle("POST /admin/versions/{v}/validation", s.requireScope(auth.ScopeAdmin, s.handleSetValidation))
	mux.Handle("GET /admin/mxcli", s.requireScope(auth.ScopeAdmin, s.handleListMxcli))
	mux.Handle("POST /admin/mxcli", s.requireScope(auth.ScopeAdmin, s.handleInstallMxcli))
	mux.Handle("POST /admin/mxcli/activate", s.requireScope(auth.ScopeAdmin, s.handleActivateMxcli))
	mux.Handle("DELETE /admin/mxcli/{version}", s.requireScope(auth.ScopeAdmin, s.handleRemoveMxcli))
	return withAccessLog(mux)
}
