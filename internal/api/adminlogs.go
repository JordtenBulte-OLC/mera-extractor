// internal/api/adminlogs.go
package api

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The log over HTTP (MERA-stage9.md Phase 4):
//
//	GET /admin/logs?lines=&rid=&contains=&file=   tail, optionally filtered
//	GET /admin/logs/files                          the rotated files, newest first
//	GET /admin/logs/files/{name}                   one file, as a download
//
// ▶ Why the file name check is the whole security story here: these are the
// classic path-traversal endpoints, and ../../../proc/self/environ holds the
// API keys. A name is used only if logrotate's own Owns accepts it (a round
// trip through the rule that names the files), and is then joined to the log
// directory. Nothing is cleaned, resolved or "made safe": anything Owns does
// not recognise is a 400 before any file is touched.

const (
	logLinesDefault = 500
	logLinesMax     = 5000
	logContainsMax  = 200
	tailChunk       = 64 << 10
)

// LogFiles is what the log endpoints need from the rotating writer
// (*logrotate.Writer). Nil when MERA_LOG_FILE is unset: then the endpoints
// answer 404, there being no file to read.
type LogFiles interface {
	Dir() string
	Owns(name string) bool
	Current() string
}

type logTail struct {
	File      string   `json:"file"`
	Lines     []string `json:"lines"`
	Truncated bool     `json:"truncated"`
}

type logFileInfo struct {
	Name       string    `json:"name"`
	SizeBytes  int64     `json:"sizeBytes"`
	ModifiedAt time.Time `json:"modifiedAt"`
}

var errNoFileLogging = errors.New("file logging is not enabled (MERA_LOG_FILE)")

// handleAdminLogs: lines default 500. A value that is not a whole number, or
// is below 1, is a 400; above 5000 it is clamped to 5000. Clamping rather
// than refusing, because asking for "a lot" has an obvious meaning; a zero or
// negative count has none.
func (s *Server) handleAdminLogs(w http.ResponseWriter, r *http.Request) {
	if s.Logs == nil {
		respondError(w, r, http.StatusNotFound, errNoFileLogging)
		return
	}
	q := r.URL.Query()

	n := logLinesDefault
	if v := q.Get("lines"); v != "" {
		parsed, err := strconv.Atoi(v)
		if err != nil || parsed < 1 {
			respondError(w, r, http.StatusBadRequest, errors.New("lines must be a whole number of at least 1"))
			return
		}
		n = min(parsed, logLinesMax)
	}

	var match []byte
	if rid := q.Get("rid"); rid != "" {
		if sanitizeRID(rid) == "" {
			respondError(w, r, http.StatusBadRequest, errors.New("rid is not a request ID"))
			return
		}
		// The rid as the log writes it: "rid=<id> ". The trailing space
		// keeps rid=abc from matching rid=abcdef.
		match = []byte("rid=" + rid + " ")
	}
	contains := q.Get("contains")
	if len(contains) > logContainsMax {
		respondError(w, r, http.StatusBadRequest, fmt.Errorf("contains is longer than %d bytes", logContainsMax))
		return
	}

	name := q.Get("file")
	if name == "" {
		name = s.currentLogFile()
		if name == "" {
			writeJSON(w, http.StatusOK, logTail{Lines: []string{}})
			return
		}
	}
	f, ok := s.openLogFile(w, r, name)
	if !ok {
		return
	}
	defer f.Close()

	keep := func(line []byte) bool {
		return (match == nil || bytes.Contains(line, match)) &&
			(contains == "" || bytes.Contains(line, []byte(contains)))
	}
	lines, truncated, err := tailLines(f, n, keep)
	if err != nil {
		respondError(w, r, http.StatusInternalServerError, fmt.Errorf("read %s: %w", name, err))
		return
	}
	annotate(r, "file", name, "lines", len(lines))
	writeJSON(w, http.StatusOK, logTail{File: name, Lines: lines, Truncated: truncated})
}

func (s *Server) handleAdminLogFiles(w http.ResponseWriter, r *http.Request) {
	if s.Logs == nil {
		respondError(w, r, http.StatusNotFound, errNoFileLogging)
		return
	}
	entries, err := os.ReadDir(s.Logs.Dir())
	if err != nil {
		respondError(w, r, http.StatusInternalServerError, err)
		return
	}
	files := []logFileInfo{}
	for _, e := range entries {
		if !e.Type().IsRegular() || !s.Logs.Owns(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue // rotated away between ReadDir and Info
		}
		files = append(files, logFileInfo{Name: e.Name(), SizeBytes: info.Size(), ModifiedAt: info.ModTime().UTC()})
	}
	slices.SortFunc(files, func(a, b logFileInfo) int {
		if c := b.ModifiedAt.Compare(a.ModifiedAt); c != 0 {
			return c
		}
		return strings.Compare(b.Name, a.Name)
	})
	annotate(r, "files", len(files))
	writeJSON(w, http.StatusOK, files)
}

func (s *Server) handleAdminLogFile(w http.ResponseWriter, r *http.Request) {
	if s.Logs == nil {
		respondError(w, r, http.StatusNotFound, errNoFileLogging)
		return
	}
	name := r.PathValue("name")
	f, ok := s.openLogFile(w, r, name)
	if !ok {
		return
	}
	defer f.Close()
	annotate(r, "file", name)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	// name passed Owns, so it is plain ASCII with no quote to escape.
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	io.Copy(w, f)
}

// openLogFile is the one place a log file is opened. 400 for a name Owns
// rejects, 404 for an allowed name that does not exist.
func (s *Server) openLogFile(w http.ResponseWriter, r *http.Request, name string) (*os.File, bool) {
	if !s.Logs.Owns(name) {
		respondError(w, r, http.StatusBadRequest, errors.New("not a log file name"))
		return nil, false
	}
	f, err := os.Open(filepath.Join(s.Logs.Dir(), name))
	if errors.Is(err, os.ErrNotExist) {
		respondError(w, r, http.StatusNotFound, errors.New("no such log file"))
		return nil, false
	}
	if err != nil {
		respondError(w, r, http.StatusInternalServerError, err)
		return nil, false
	}
	return f, true
}

// currentLogFile is the file being written, or, before this process has
// written anything (it always has, by the time a request arrives), the
// newest file in the directory.
func (s *Server) currentLogFile() string {
	if c := s.Logs.Current(); c != "" {
		return c
	}
	entries, _ := os.ReadDir(s.Logs.Dir())
	newest := ""
	for _, e := range entries {
		if s.Logs.Owns(e.Name()) && e.Name() > newest {
			newest = e.Name()
		}
	}
	return newest
}

// tailLines returns up to n of the last lines of f for which keep is true,
// oldest first, reading backwards from the end in tailChunk pieces, so a 10 MB
// file costs a few chunks for an unfiltered tail, never a full load.
// truncated means the read stopped at n with more of the file before it.
//
// An incomplete last line (a record still being written) is returned as it
// is: it is real output, and dropping it would hide the newest thing in the
// log.
func tailLines(f *os.File, n int, keep func([]byte) bool) (lines []string, truncated bool, err error) {
	info, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	pos := info.Size()
	var carry []byte // the start of a line whose beginning is in an earlier chunk
	found := make([]string, 0, min(n, 1024))
	buf := make([]byte, tailChunk)

	emit := func(line []byte) bool {
		line = bytes.TrimSuffix(line, []byte("\r"))
		if keep(line) {
			found = append(found, string(line))
		}
		return len(found) == n
	}

	first := true
	for pos > 0 {
		size := int64(tailChunk)
		if pos < size {
			size = pos
		}
		pos -= size
		chunk := buf[:size]
		if _, err := f.ReadAt(chunk, pos); err != nil && err != io.EOF {
			return nil, false, err
		}
		data := append(append([]byte{}, chunk...), carry...)
		if first {
			// The file's final newline ends the last line; it does not start
			// an empty one after it.
			data = bytes.TrimSuffix(data, []byte("\n"))
			first = false
		}
		for {
			i := bytes.LastIndexByte(data, '\n')
			if i < 0 {
				break
			}
			if emit(data[i+1:]) {
				slices.Reverse(found)
				return found, pos > 0 || i > 0, nil
			}
			data = data[:i]
		}
		carry = data
	}
	if len(carry) > 0 && !first {
		if emit(carry) {
			slices.Reverse(found)
			return found, false, nil
		}
	}
	slices.Reverse(found)
	return found, false, nil
}
