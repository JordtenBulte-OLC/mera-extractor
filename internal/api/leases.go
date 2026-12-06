// internal/api/leases.go
package api

import (
	"errors"
	"sync"
)

// mxLeases counts the /extract runs using each mx version, so
// DELETE /admin/versions/{v} can refuse to pull a version out from under one
// (MERA-stage9.md Phase 5).
//
// ▶ Why a lease and not "open files survive unlink": mx is .NET and loads
// assemblies lazily, so a later load in the middle of a diff would fail.
//
// The check and the removal are one step under mu: beginRemove fails while
// any lease is held, and once it succeeds the version is marked gone, so a
// run that picked the version just before (mx.Highest, then acquire) is told
// so instead of exec'ing a path that is being renamed away. gone is cleared
// when the version is installed again.
type mxLeases struct {
	mu    sync.Mutex
	count map[string]int
	gone  map[string]bool
}

var errVersionRemoved = errors.New("this mx version was removed while the request was starting; retry")

// acquire takes a lease on version. The release func is idempotent.
func (l *mxLeases) acquire(version string) (func(), error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.gone[version] {
		return func() {}, errVersionRemoved
	}
	if l.count == nil {
		l.count = map[string]int{}
	}
	l.count[version]++
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			if l.count[version]--; l.count[version] <= 0 {
				delete(l.count, version)
			}
		})
	}, nil
}

func (l *mxLeases) inUse(version string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.count[version]
}

// remove runs rename (taking version out of /opt/mx) only if no lease is
// held, and marks version gone. It returns the number of leases if it refused.
func (l *mxLeases) remove(version string, rename func() error) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n := l.count[version]; n > 0 {
		return n, nil
	}
	if err := rename(); err != nil {
		return 0, err
	}
	if l.gone == nil {
		l.gone = map[string]bool{}
	}
	l.gone[version] = true
	return 0, nil
}

func (l *mxLeases) installed(version string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.gone, version)
}
