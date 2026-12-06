// internal/api/adminversions.go
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"mera-extractor/internal/mx"
	"mera-extractor/internal/versions"
)

// Version management (MERA-stage9.md Phase 5):
//
//	GET    /admin/versions                     installed mx versions
//	POST   /admin/versions {"version"}         install one (202, a job)
//	DELETE /admin/versions/{v}                 remove one (202, a job)
//	POST   /admin/versions/{v}/validation      mark "diff" by hand after a real review
//	GET    /admin/mxcli                        active and installed mxcli
//	POST   /admin/mxcli {"version"}            install one, not activated (202, a job)
//	POST   /admin/mxcli/activate {"version"}   swap current (200)
//	DELETE /admin/mxcli/{version}              remove a non-active one (200)
//
// Every name taken from a request becomes a directory name, so each is checked
// by the one rule for its kind (mx.IsVersionLike, versions.IsMxcliTag) before
// anything touches the disk.

const (
	kindMxInstall    = "mx-install"
	kindMxRemove     = "mx-remove"
	kindMxcliInstall = "mxcli-install"
)

var errNoVersionStore = errors.New("version management is not configured")

type versionInfo struct {
	Version     string     `json:"version"`
	SizeBytes   int64      `json:"sizeBytes"`
	InstalledAt *time.Time `json:"installedAt"`
	Validation  string     `json:"validation"`
	InUse       int        `json:"inUse"`
	Seed        bool       `json:"seed"`
}

type versionBody struct {
	Version    string `json:"version"`
	Validation string `json:"validation"`
}

func readVersionBody(w http.ResponseWriter, r *http.Request) (versionBody, bool) {
	var b versionBody
	dec := json.NewDecoder(io.LimitReader(r.Body, 4<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil {
		respondError(w, r, http.StatusBadRequest, fmt.Errorf("body: %w", err))
		return b, false
	}
	return b, true
}

func jobAccepted(w http.ResponseWriter, r *http.Request, j *adminJob) {
	annotate(r, "job", j.ID)
	w.Header().Set("Location", "/admin/jobs/"+j.ID)
	writeJSON(w, http.StatusAccepted, map[string]string{"jobId": j.ID})
}

func (s *Server) installedMx() ([]string, error) {
	bins, err := s.Deps.withDefaults().MxListVersions(s.MxRoot)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(bins))
	for i, b := range bins {
		out[i] = b.Version
	}
	return out, nil
}

func (s *Server) versionInfo(v string) versionInfo {
	vi := versionInfo{Version: v, Validation: versions.ValidationNone,
		InUse: s.mxLeases.inUse(v), Seed: slices.Contains(s.SeedVersions, v)}
	m, err := s.MxStore.ReadMeta(v)
	if err == nil {
		vi.InstalledAt, vi.Validation, vi.SizeBytes = m.InstalledAt, m.Validation, m.SizeBytes
	}
	if vi.SizeBytes == 0 {
		// No size recorded (a version from an older image). Versions never
		// change once in place, so one walk per process is enough.
		if c, ok := s.mxSizes.Load(v); ok {
			vi.SizeBytes = c.(int64)
		} else if n, err := versions.DirSize(filepath.Join(s.MxRoot, v)); err == nil {
			s.mxSizes.Store(v, n)
			vi.SizeBytes = n
		}
	}
	return vi
}

func (s *Server) handleListVersions(w http.ResponseWriter, r *http.Request) {
	if s.MxStore == nil {
		respondError(w, r, http.StatusNotFound, errNoVersionStore)
		return
	}
	installed, err := s.installedMx()
	if err != nil {
		respondError(w, r, http.StatusInternalServerError, err)
		return
	}
	out := make([]versionInfo, 0, len(installed))
	for _, v := range installed {
		out = append(out, s.versionInfo(v))
	}
	annotate(r, "versions", len(out))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleInstallVersion(w http.ResponseWriter, r *http.Request) {
	if s.MxStore == nil {
		respondError(w, r, http.StatusNotFound, errNoVersionStore)
		return
	}
	b, ok := readVersionBody(w, r)
	if !ok {
		return
	}
	v := b.Version
	if !mx.IsVersionLike(v) {
		respondError(w, r, http.StatusBadRequest, fmt.Errorf("%q is not a Mendix version", v))
		return
	}
	annotate(r, "version", v)
	if installed, err := s.installedMx(); err == nil && slices.Contains(installed, v) {
		respondError(w, r, http.StatusConflict, fmt.Errorf("%s is already installed", v))
		return
	}
	if msg := s.lowSpace(); msg != "" {
		respondError(w, r, http.StatusInsufficientStorage, errors.New(msg))
		return
	}
	j, err := s.enqueueAdmin(kindMxInstall, v, []string{kindMxInstall, kindMxRemove}, s.mxInstallWork(v))
	if errors.Is(err, errJobConflict) {
		respondError(w, r, http.StatusConflict, fmt.Errorf("%s: %w", v, err))
		return
	}
	if err != nil {
		respondError(w, r, http.StatusServiceUnavailable, err)
		return
	}
	jobAccepted(w, r, j)
}

// mxInstallWork is the install job's body.
func (s *Server) mxInstallWork(v string) adminWork {
	return func(ctx context.Context, logf versions.Logf) error {
		if msg := s.lowSpace(); msg != "" {
			// Checked again: a queued job may start long after the POST.
			return errors.New(msg)
		}
		if err := s.MxStore.Install(ctx, v, jobSuffix(), logf); err != nil {
			return err
		}
		s.mxLeases.installed(v)
		s.mxSizes.Delete(v)
		return nil
	}
}

// jobSuffix makes staging names unique. Not the job ID itself: the work
// func is built before the job exists, and uniqueness is all that matters.
func jobSuffix() string { return fmt.Sprintf("%d", time.Now().UnixNano()) }

// lowSpace is "" when /work and /opt/mx both have MERA_MIN_FREE_BYTES free.
func (s *Server) lowSpace() string {
	d := s.Deps.withDefaults()
	for _, p := range []struct{ key, path string }{{"work", s.WorkRoot}, {"mx", s.MxRoot}} {
		free, _, err := d.DiskSpace(p.path)
		if err != nil {
			continue // cannot tell; the install itself will fail if it is really full
		}
		if free < s.minFreeBytes() {
			return fmt.Sprintf("not enough free space on %s (%s): %s free, MERA_MIN_FREE_BYTES is %s",
				p.key, p.path, humanBytes(free), humanBytes(s.minFreeBytes()))
		}
	}
	return ""
}

func (s *Server) handleRemoveVersion(w http.ResponseWriter, r *http.Request) {
	if s.MxStore == nil {
		respondError(w, r, http.StatusNotFound, errNoVersionStore)
		return
	}
	v := r.PathValue("v")
	if !mx.IsVersionLike(v) {
		respondError(w, r, http.StatusBadRequest, fmt.Errorf("%q is not a Mendix version", v))
		return
	}
	annotate(r, "version", v)
	installed, err := s.installedMx()
	if err != nil {
		respondError(w, r, http.StatusInternalServerError, err)
		return
	}
	if !slices.Contains(installed, v) {
		respondError(w, r, http.StatusNotFound, fmt.Errorf("%s is not installed", v))
		return
	}
	if len(installed) == 1 {
		respondError(w, r, http.StatusConflict, fmt.Errorf("%s is the last installed version; /extract would have none", v))
		return
	}
	var trash string
	n, err := s.mxLeases.remove(v, func() (err error) {
		trash, err = s.MxStore.MoveToTrash(v, time.Now())
		return err
	})
	if err != nil {
		respondError(w, r, http.StatusInternalServerError, err)
		return
	}
	if n > 0 {
		respondError(w, r, http.StatusConflict, fmt.Errorf("%s is in use by %d running extraction(s)", v, n))
		return
	}
	s.mxSizes.Delete(v)
	// The version is already gone from /health and /extract; the job only
	// frees the disk. If it fails, the startup sweep finishes it.
	j, err := s.enqueueAdmin(kindMxRemove, v, nil, func(_ context.Context, logf versions.Logf) error {
		logf("removing " + trash)
		return os.RemoveAll(trash)
	})
	if err != nil {
		respondError(w, r, http.StatusServiceUnavailable, err)
		return
	}
	jobAccepted(w, r, j)
}

func (s *Server) handleSetValidation(w http.ResponseWriter, r *http.Request) {
	if s.MxStore == nil {
		respondError(w, r, http.StatusNotFound, errNoVersionStore)
		return
	}
	v := r.PathValue("v")
	if !mx.IsVersionLike(v) {
		respondError(w, r, http.StatusBadRequest, fmt.Errorf("%q is not a Mendix version", v))
		return
	}
	b, ok := readVersionBody(w, r)
	if !ok {
		return
	}
	if b.Validation != versions.ValidationDiff && b.Validation != versions.ValidationSmoke {
		respondError(w, r, http.StatusBadRequest, errors.New(`validation must be "diff" or "smoke"`))
		return
	}
	if installed, err := s.installedMx(); err != nil || !slices.Contains(installed, v) {
		respondError(w, r, http.StatusNotFound, fmt.Errorf("%s is not installed", v))
		return
	}
	if _, err := s.MxStore.SetValidation(v, b.Validation); err != nil {
		respondError(w, r, http.StatusInternalServerError, err)
		return
	}
	annotate(r, "version", v, "validation", b.Validation)
	writeJSON(w, http.StatusOK, s.versionInfo(v))
}

type mxcliList struct {
	Active    string   `json:"active"`
	Installed []string `json:"installed"`
}

func (s *Server) handleListMxcli(w http.ResponseWriter, r *http.Request) {
	if s.Mxcli == nil {
		respondError(w, r, http.StatusNotFound, errNoVersionStore)
		return
	}
	list, err := s.Mxcli.List()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		respondError(w, r, http.StatusInternalServerError, err)
		return
	}
	active, _ := s.Mxcli.Active()
	writeJSON(w, http.StatusOK, mxcliList{Active: active, Installed: append([]string{}, list...)})
}

func (s *Server) handleInstallMxcli(w http.ResponseWriter, r *http.Request) {
	if s.Mxcli == nil {
		respondError(w, r, http.StatusNotFound, errNoVersionStore)
		return
	}
	b, ok := readVersionBody(w, r)
	if !ok {
		return
	}
	v := b.Version
	if v != "latest" && !versions.IsMxcliTag(v) {
		respondError(w, r, http.StatusBadRequest, fmt.Errorf(`%q is not an mxcli release tag (like "v0.35.0") or "latest"`, v))
		return
	}
	annotate(r, "version", v)
	if v != "latest" && s.Mxcli.Installed(v) {
		respondError(w, r, http.StatusConflict, fmt.Errorf("%s is already installed", v))
		return
	}
	j, err := s.enqueueAdmin(kindMxcliInstall, v, []string{kindMxcliInstall}, s.mxcliInstallWork(v, false))
	if errors.Is(err, errJobConflict) {
		respondError(w, r, http.StatusConflict, fmt.Errorf("%s: %w", v, err))
		return
	}
	if err != nil {
		respondError(w, r, http.StatusServiceUnavailable, err)
		return
	}
	jobAccepted(w, r, j)
}

func (s *Server) mxcliInstallWork(v string, activate bool) adminWork {
	return func(ctx context.Context, logf versions.Logf) error {
		tag, err := s.Mxcli.Install(ctx, v, jobSuffix(), logf)
		if err != nil || !activate {
			return err
		}
		if err := s.Mxcli.Activate(tag); err != nil {
			return fmt.Errorf("activate %s: %w", tag, err)
		}
		logf("activated " + tag)
		return nil
	}
}

func (s *Server) handleActivateMxcli(w http.ResponseWriter, r *http.Request) {
	if s.Mxcli == nil {
		respondError(w, r, http.StatusNotFound, errNoVersionStore)
		return
	}
	b, ok := readVersionBody(w, r)
	if !ok {
		return
	}
	v := b.Version
	if !versions.IsMxcliTag(v) {
		respondError(w, r, http.StatusBadRequest, fmt.Errorf("%q is not an mxcli release tag", v))
		return
	}
	annotate(r, "version", v)
	if !s.Mxcli.Installed(v) {
		respondError(w, r, http.StatusNotFound, fmt.Errorf("%s is not installed", v))
		return
	}
	// Not a correctness lock (the swap is atomic either way): an extraction
	// that rendered half its units with one mxcli and half with another would
	// report one mxcliVersion for output from two.
	if n := s.inflight.running(); n > 0 {
		respondError(w, r, http.StatusConflict, fmt.Errorf("%d extraction(s) running; activate when idle", n))
		return
	}
	if err := s.Mxcli.Activate(v); err != nil {
		respondError(w, r, http.StatusInternalServerError, err)
		return
	}
	annotate(r, "activated", v)
	active, _ := s.Mxcli.Active()
	list, _ := s.Mxcli.List()
	writeJSON(w, http.StatusOK, mxcliList{Active: active, Installed: append([]string{}, list...)})
}

func (s *Server) handleRemoveMxcli(w http.ResponseWriter, r *http.Request) {
	if s.Mxcli == nil {
		respondError(w, r, http.StatusNotFound, errNoVersionStore)
		return
	}
	v := r.PathValue("version")
	if !versions.IsMxcliTag(v) {
		respondError(w, r, http.StatusBadRequest, fmt.Errorf("%q is not an mxcli release tag", v))
		return
	}
	annotate(r, "version", v)
	if !s.Mxcli.Installed(v) {
		respondError(w, r, http.StatusNotFound, fmt.Errorf("%s is not installed", v))
		return
	}
	if active, _ := s.Mxcli.Active(); active == v {
		respondError(w, r, http.StatusConflict, fmt.Errorf("%s is the active mxcli; activate another first", v))
		return
	}
	if err := s.Mxcli.Remove(v); err != nil {
		respondError(w, r, http.StatusInternalServerError, err)
		return
	}
	active, _ := s.Mxcli.Active()
	list, _ := s.Mxcli.List()
	writeJSON(w, http.StatusOK, mxcliList{Active: active, Installed: append([]string{}, list...)})
}

// Seed queues the startup installs (MERA-stage9.md Phase 5): mxcli first when
// /opt/mxcli has none (installed and activated), then one mx install per
// SeedVersions line when /opt/mx has none. If mxcli builds exist but none is
// active (a crash between install and activate), the newest is activated.
// Nothing here fails startup: a seed that cannot run is a failed job, visible
// in /admin/jobs and the log.
func (s *Server) Seed(mxcliVersion string) {
	if s.Mxcli != nil {
		list, _ := s.Mxcli.List()
		active, _ := s.Mxcli.Active()
		switch {
		case len(list) == 0:
			if mxcliVersion == "" {
				mxcliVersion = "latest"
			}
			s.enqueueAdmin(kindMxcliInstall, mxcliVersion, []string{kindMxcliInstall}, s.mxcliInstallWork(mxcliVersion, true))
		case active == "" || !slices.Contains(list, active):
			newest := list[len(list)-1]
			if err := s.Mxcli.Activate(newest); err != nil {
				log.Printf("seed: no active mxcli and activating %s failed: %v", newest, err)
			} else {
				log.Printf("seed: no active mxcli; activated the newest installed, %s", newest)
			}
		}
	}
	if s.MxStore != nil {
		installed, err := s.installedMx()
		if err == nil && len(installed) == 0 {
			log.Printf("seed: no mx versions under %s; queueing %d install(s) from the seed list", s.MxRoot, len(s.SeedVersions))
			for _, v := range s.SeedVersions {
				if !mx.IsVersionLike(v) {
					log.Printf("seed: skipping %q, not a Mendix version", v)
					continue
				}
				s.enqueueAdmin(kindMxInstall, v, []string{kindMxInstall}, s.mxInstallWork(v))
			}
		}
	}
}

// ReadSeedList parses mx-versions.txt: one version per line, blank lines and
// #-comments ignored (the same rule the Dockerfile's bundled target uses).
func ReadSeedList(content string) []string {
	var out []string
	for _, line := range strings.Split(content, "\n") {
		line, _, _ = strings.Cut(line, "#")
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}
