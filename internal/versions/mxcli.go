// internal/versions/mxcli.go
package versions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"mera-extractor/internal/mxcli"
)

// DefaultMxcliReleases is the GitHub releases API of mendixlabs/mxcli.
const DefaultMxcliReleases = "https://api.github.com/repos/mendixlabs/mxcli/releases"

// Current is the symlink every mxcli call goes through (MERA_MXCLI_BIN
// defaults to Root/current/mxcli).
const Current = "current"

var mxcliTag = regexp.MustCompile(`^v\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$`)

// IsMxcliTag reports whether v is a release tag like "v0.35.0". It names a
// directory under /opt/mxcli, so nothing else is accepted.
func IsMxcliTag(v string) bool { return len(v) <= 64 && mxcliTag.MatchString(v) }

// MxcliStore manages /opt/mxcli: one dir per release tag holding the binary,
// and the Current symlink naming the active one.
type MxcliStore struct {
	Root     string       // /opt/mxcli (MERA_MXCLI_ROOT)
	Releases string       // zero means DefaultMxcliReleases; tests point it at httptest
	Client   *http.Client // zero means a client with a 10-minute timeout
	Arch     string       // zero means runtime.GOARCH
}

// List returns the installed tags, oldest first.
func (s *MxcliStore) List() ([]string, error) {
	entries, err := os.ReadDir(s.Root)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() || !IsMxcliTag(e.Name()) {
			continue
		}
		if info, err := os.Stat(filepath.Join(s.Root, e.Name(), "mxcli")); err == nil && info.Mode().IsRegular() {
			out = append(out, e.Name())
		}
	}
	slices.SortFunc(out, compareTags)
	return out, nil
}

// Active is the tag Current points at, "" when there is no Current.
func (s *MxcliStore) Active() (string, error) {
	target, err := os.Readlink(filepath.Join(s.Root, Current))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return filepath.Base(target), nil
}

// Installed reports whether tag is in List.
func (s *MxcliStore) Installed(tag string) bool {
	list, _ := s.List()
	return slices.Contains(list, tag)
}

type ghRelease struct {
	TagName string    `json:"tag_name"`
	Assets  []ghAsset `json:"assets"`
}

type ghAsset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Size   int64  `json:"size"`
	Digest string `json:"digest"` // "sha256:<hex>", when GitHub has one
}

// Install downloads version ("latest" or a tag) for this container's arch
// into Root/.staging-<tag>-<job>, checks it, and renames it to Root/<tag>. It
// does not activate. A tag that is already installed is a no-op, which is
// what "install latest" means when latest is already there.
func (s *MxcliStore) Install(ctx context.Context, version, jobID string, logf Logf) (tag string, err error) {
	rel, err := s.release(ctx, version)
	if err != nil {
		return "", err
	}
	tag = rel.TagName
	if !IsMxcliTag(tag) {
		return "", fmt.Errorf("release has an unexpected tag %q", tag)
	}
	logf("release " + tag)
	if s.Installed(tag) {
		logf(tag + " is already installed; nothing to do")
		return tag, nil
	}
	arch := s.Arch
	if arch == "" {
		arch = runtime.GOARCH
	}
	want := "mxcli-linux-" + arch
	i := slices.IndexFunc(rel.Assets, func(a ghAsset) bool { return a.Name == want })
	if i < 0 {
		return "", fmt.Errorf("release %s has no asset %s", tag, want)
	}
	asset := rel.Assets[i]

	staging := filepath.Join(s.Root, ".staging-"+tag+"-"+jobID)
	defer func() {
		if err != nil {
			os.RemoveAll(staging)
		}
	}()
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return "", err
	}
	bin := filepath.Join(staging, "mxcli")
	logf(fmt.Sprintf("downloading %s (%d MB)", asset.Name, asset.Size>>20))
	sum, err := s.download(ctx, asset.URL, bin)
	if err != nil {
		return "", err
	}
	logf("sha256 " + sum)
	switch digest, ok := strings.CutPrefix(asset.Digest, "sha256:"); {
	case !ok:
		logf("the release publishes no sha256 digest for " + asset.Name + "; not verified")
	case !strings.EqualFold(digest, sum):
		return "", fmt.Errorf("checksum mismatch: release says %s, download is %s", digest, sum)
	default:
		logf("sha256 matches the release's digest")
	}

	vctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, runErr := command(vctx, bin, "--version").CombinedOutput()
	got, perr := mxcli.ParseVersion(string(out))
	if runErr != nil || perr != nil {
		return "", fmt.Errorf("downloaded mxcli does not run: %v %v: %q", runErr, perr, strings.TrimSpace(string(out)))
	}
	if got != tag {
		// Not fatal: the directory is named by the release tag either way.
		logf(fmt.Sprintf("warning: release %s reports itself as %s", tag, got))
	}
	logf("mxcli --version: " + got)
	if err := os.Rename(staging, filepath.Join(s.Root, tag)); err != nil {
		return "", fmt.Errorf("move into place: %w", err)
	}
	return tag, nil
}

func (s *MxcliStore) client() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	return &http.Client{Timeout: 10 * time.Minute}
}

func (s *MxcliStore) release(ctx context.Context, version string) (ghRelease, error) {
	base := s.Releases
	if base == "" {
		base = DefaultMxcliReleases
	}
	url := base + "/latest"
	if version != "latest" {
		url = base + "/tags/" + version
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return ghRelease{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := s.client().Do(req)
	if err != nil {
		return ghRelease{}, fmt.Errorf("GitHub release %s: %w", version, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ghRelease{}, fmt.Errorf("GitHub release %s: %s", version, resp.Status)
	}
	var rel ghRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&rel); err != nil {
		return ghRelease{}, fmt.Errorf("GitHub release %s: %w", version, err)
	}
	return rel, nil
}

// download writes url to path (mode 0755) and returns its hex SHA-256.
func (s *MxcliStore) download(ctx context.Context, url, path string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := s.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download: %s", resp.Status)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), resp.Body); err != nil {
		f.Close()
		return "", fmt.Errorf("download: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Activate points Current at tag atomically: a new symlink, renamed over the
// old one. A reader resolving Root/current/mxcli sees the old binary or the
// new one, never neither.
func (s *MxcliStore) Activate(tag string) error {
	if !s.Installed(tag) {
		return fmt.Errorf("%s is not installed", tag)
	}
	tmp := filepath.Join(s.Root, Current+".new")
	os.Remove(tmp)
	if err := os.Symlink(tag, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(s.Root, Current)); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// Remove deletes an installed tag that is not the active one.
func (s *MxcliStore) Remove(tag string) error {
	if active, _ := s.Active(); active == tag {
		return fmt.Errorf("%s is the active mxcli", tag)
	}
	return os.RemoveAll(filepath.Join(s.Root, tag))
}

// compareTags orders "v0.9.0" before "v0.35.0" (numeric, not string).
func compareTags(a, b string) int {
	pa, pb := tagParts(a), tagParts(b)
	for i := range 3 {
		if pa[i] != pb[i] {
			if pa[i] < pb[i] {
				return -1
			}
			return 1
		}
	}
	return strings.Compare(a, b)
}

func tagParts(t string) [3]int {
	var p [3]int
	core, _, _ := strings.Cut(strings.TrimPrefix(t, "v"), "-")
	for i, s := range strings.SplitN(core, ".", 3) {
		fmt.Sscanf(s, "%d", &p[i])
	}
	return p
}
