// internal/versions/sweep.go
package versions

import (
	"os"
	"path/filepath"
)

// Sweep removes what an install or removal left behind when the process died
// mid-job: Root/.staging-* and Root/.trash-* under /opt/mx, .staging-* and a
// stray current.new under /opt/mxcli, and everything in the fetch scratch.
// Run once at startup, before any job can start, so nothing it removes can
// belong to live work. Each removal is logged; a failure is logged and
// skipped (degrade, don't fail).
func Sweep(mxRoot, mxcliRoot, scratch string, logf Logf) {
	var paths []string
	for _, pat := range []string{
		filepath.Join(mxRoot, ".staging-*"),
		filepath.Join(mxRoot, ".trash-*"),
		filepath.Join(mxcliRoot, ".staging-*"),
		filepath.Join(mxcliRoot, Current+".new"),
		filepath.Join(scratch, "*"),
	} {
		m, _ := filepath.Glob(pat)
		paths = append(paths, m...)
	}
	// filepath.Glob's "*" skips nothing, dot-files included, which is wanted
	// for the scratch dir (fetch-mx.sh writes mxbuild-<v>* there).
	for _, p := range paths {
		if err := os.RemoveAll(p); err != nil {
			logf("startup sweep: could not remove " + p + ": " + err.Error())
			continue
		}
		logf("startup sweep: removed " + p)
	}
}
