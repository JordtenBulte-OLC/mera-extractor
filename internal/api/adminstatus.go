// internal/api/adminstatus.go
package api

import (
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// GET /admin/status (MERA-stage9.md Phase 4): one call for the MERA admin
// page. Always 200; "degraded" plus warnings when something needs attention.

// DefaultMinFreeBytes is MERA_MIN_FREE_BYTES' default: below it on /work or
// /opt/mx, status warns (and Phase 5 refuses an install).
const DefaultMinFreeBytes = 3 << 30

// mxUsageTTL: walking every installed mx tree is thousands of stat calls,
// too many for each dashboard refresh.
const mxUsageTTL = 60 * time.Second

type adminStatus struct {
	Status    string               `json:"status"` // ok | degraded
	Extractor extractorInfo        `json:"extractor"`
	Mxcli     mxcliInfo            `json:"mxcli"`
	MxVersion []string             `json:"mxVersions"`
	Disk      map[string]*diskInfo `json:"disk"`
	Jobs      jobCounts            `json:"jobs"`
	Warnings  []string             `json:"warnings"`
}

type extractorInfo struct {
	Version   string    `json:"version"`
	StartedAt time.Time `json:"startedAt"`
	UptimeSec int64     `json:"uptimeSec"`
}

type mxcliInfo struct {
	Active string `json:"active"`
	// Installed is every mxcli version on disk. Until Phase 5 puts them on a
	// volume there is exactly one, the one on PATH.
	Installed []string `json:"installed"`
}

type diskInfo struct {
	Path       string  `json:"path"`
	FreeBytes  *uint64 `json:"freeBytes,omitempty"`
	TotalBytes *uint64 `json:"totalBytes,omitempty"`
	UsedBytes  *int64  `json:"usedBytes,omitempty"`
}

type jobCounts struct {
	ExtractRunning int `json:"extractRunning"`
	// ExtractQueued is always 0: there is no queue. Past MERA_MAX_JOBS a
	// POST /extract is refused with 429 instead. Kept so the shape does not
	// change if a queue is ever added.
	ExtractQueued int `json:"extractQueued"`
	AdminRunning  int `json:"adminRunning"`
}

// usageCache remembers one directory's size for mxUsageTTL.
type usageCache struct {
	mu   sync.Mutex
	path string
	at   time.Time
	used int64
}

func (c *usageCache) get(path string, now time.Time) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.path == path && now.Sub(c.at) < mxUsageTTL {
		return c.used, nil
	}
	used, err := dirSize(path)
	if err != nil {
		return 0, err
	}
	c.path, c.at, c.used = path, now, used
	return used, nil
}

// dirSize adds up regular files under root, without following symlinks.
func dirSize(root string) (int64, error) {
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

func (s *Server) minFreeBytes() uint64 {
	if s.MinFreeBytes > 0 {
		return uint64(s.MinFreeBytes)
	}
	return DefaultMinFreeBytes
}

func (s *Server) handleAdminStatus(w http.ResponseWriter, r *http.Request) {
	d := s.Deps.withDefaults()
	now := s.now()
	st := adminStatus{
		Status: "ok",
		Extractor: extractorInfo{
			Version:   s.Version,
			StartedAt: s.StartedAt.UTC(),
			UptimeSec: int64(now.Sub(s.StartedAt).Seconds()),
		},
		Mxcli:     mxcliInfo{Installed: []string{}},
		MxVersion: []string{},
		Disk:      map[string]*diskInfo{},
		Warnings:  []string{},
	}
	if st.Extractor.Version == "" {
		st.Extractor.Version = "unknown"
	}
	warn := func(format string, a ...any) {
		st.Status = "degraded"
		st.Warnings = append(st.Warnings, fmt.Sprintf(format, a...))
	}

	if v, err := d.MxcliVersion(r.Context()); err != nil {
		warn("mxcli unavailable: %v", err)
	} else {
		st.Mxcli.Active = v
		st.Mxcli.Installed = []string{v}
	}
	if s.Mxcli != nil {
		if list, err := s.Mxcli.List(); err == nil {
			st.Mxcli.Installed = append([]string{}, list...)
		}
	}

	if bins, err := d.MxListVersions(s.MxRoot); err != nil {
		warn("mx versions: %v", err)
	} else {
		for _, b := range bins {
			st.MxVersion = append(st.MxVersion, b.Version)
		}
		if len(bins) == 0 {
			warn("no mx binaries installed; /extract cannot run")
		}
	}

	// Free space, and the low-space warning Phase 5 also uses to refuse an
	// install. A filesystem we cannot stat is a warning, not a failure.
	space := func(key, path string) *diskInfo {
		di := &diskInfo{Path: path}
		free, total, err := d.DiskSpace(path)
		if err != nil {
			warn("disk %s (%s): %v", key, path, err)
			return di
		}
		di.FreeBytes, di.TotalBytes = &free, &total
		if free < s.minFreeBytes() {
			warn("low disk space on %s (%s): %s free, below MERA_MIN_FREE_BYTES %s",
				key, path, humanBytes(free), humanBytes(s.minFreeBytes()))
		}
		return di
	}
	st.Disk["work"] = space("work", s.WorkRoot)
	mxDisk := space("mx", s.MxRoot)
	if used, err := s.mxUsage.get(s.MxRoot, now); err != nil {
		warn("size of %s: %v", s.MxRoot, err)
	} else {
		mxDisk.UsedBytes = &used
	}
	st.Disk["mx"] = mxDisk

	if s.Logs != nil {
		logs := &diskInfo{Path: s.Logs.Dir()}
		if used, err := s.logFilesSize(); err != nil {
			warn("size of %s: %v", s.Logs.Dir(), err)
		} else {
			logs.UsedBytes = &used
		}
		st.Disk["logs"] = logs
	}

	st.Jobs = jobCounts{ExtractRunning: s.inflight.running(), AdminRunning: s.adminJobs.running()}

	annotate(r, "status", st.Status, "warnings", len(st.Warnings))
	writeJSON(w, http.StatusOK, st)
}

// logFilesSize adds up the rotated log files only, not whatever else shares
// the directory.
func (s *Server) logFilesSize() (int64, error) {
	entries, err := os.ReadDir(s.Logs.Dir())
	if err != nil {
		return 0, err
	}
	var total int64
	for _, e := range entries {
		if !s.Logs.Owns(e.Name()) {
			continue
		}
		if info, err := e.Info(); err == nil {
			total += info.Size()
		}
	}
	return total, nil
}

func humanBytes(b uint64) string {
	const unit = 1 << 10
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := uint64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}
