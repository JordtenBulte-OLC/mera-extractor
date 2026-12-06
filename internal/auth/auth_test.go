// internal/auth/auth_test.go
package auth

import (
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

var (
	extractKey = strings.Repeat("e", 40)
	adminKey   = strings.Repeat("a", 40)
)

func mustKeys(t *testing.T) *StaticKeys {
	t.Helper()
	k, err := NewStaticKeys([]byte(extractKey), []byte(adminKey))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestStaticKeys_Authenticate(t *testing.T) {
	k := mustKeys(t)
	cases := []struct {
		name   string
		header string // "" = no Authorization header
		want   []Scope
		err    error
	}{
		{"no header", "", nil, ErrNoCredentials},
		{"basic scheme", "Basic " + extractKey, nil, ErrInvalidCredentials},
		{"bearer, no space", "Bearer", nil, ErrInvalidCredentials},
		{"bearer, empty key", "Bearer ", nil, ErrInvalidCredentials},
		{"wrong key", "Bearer " + strings.Repeat("x", 40), nil, ErrInvalidCredentials},
		{"key prefix", "Bearer " + extractKey[:39], nil, ErrInvalidCredentials},
		{"key plus extra", "Bearer " + extractKey + "x", nil, ErrInvalidCredentials},
		{"extra space before key", "Bearer  " + extractKey, nil, ErrInvalidCredentials},
		{"service key", "Bearer " + extractKey, []Scope{ScopeExtract}, nil},
		{"admin key", "Bearer " + adminKey, []Scope{ScopeAdmin}, nil},
		{"scheme is case-insensitive", "bearer " + adminKey, []Scope{ScopeAdmin}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			if tc.header != "" {
				r.Header.Set("Authorization", tc.header)
			}
			got, err := k.Authenticate(r)
			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if len(got) != len(tc.want) || (len(got) == 1 && got[0] != tc.want[0]) {
				t.Errorf("scopes = %v, want %v", got, tc.want)
			}
		})
	}
}

// The admin key must not double as the service key: that is the whole point
// of having two.
func TestStaticKeys_AdminKeyDoesNotCarryExtract(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Authorization", "Bearer "+adminKey)
	got, _ := mustKeys(t).Authenticate(r)
	if Has(got, ScopeExtract) {
		t.Errorf("admin key carries extract scope: %v", got)
	}
}

func TestNewStaticKeys_Rejects(t *testing.T) {
	short := strings.Repeat("s", MinKeyBytes-1)
	for name, kv := range map[string][2]string{
		"short service key": {short, adminKey},
		"short admin key":   {extractKey, short},
		"identical keys":    {extractKey, extractKey},
	} {
		if _, err := NewStaticKeys([]byte(kv[0]), []byte(kv[1])); err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), kv[0]) || strings.Contains(err.Error(), kv[1]) {
			t.Errorf("%s: error text contains a key: %v", name, err)
		}
	}
	if _, err := NewStaticKeys([]byte(strings.Repeat("e", MinKeyBytes)), []byte(adminKey)); err != nil {
		t.Errorf("exactly MinKeyBytes rejected: %v", err)
	}
}

// fakeEnv builds the two injected functions for Load.
func fakeEnv(env map[string]string, files map[string]string) (func(string) string, func(string) ([]byte, error)) {
	getenv := func(k string) string { return env[k] }
	readFile := func(p string) ([]byte, error) {
		if c, ok := files[p]; ok {
			return []byte(c), nil
		}
		return nil, fs.ErrNotExist
	}
	return getenv, readFile
}

func authWith(t *testing.T, cfg Config, key string) []Scope {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Authorization", "Bearer "+key)
	got, err := cfg.Auth.Authenticate(r)
	if err != nil {
		t.Fatalf("key rejected: %v", err)
	}
	return got
}

func TestLoad_FilesWithTrailingNewlineAreAccepted(t *testing.T) {
	getenv, readFile := fakeEnv(
		map[string]string{
			"MERA_API_KEY_FILE":   "/run/secrets/api",
			"MERA_ADMIN_KEY_FILE": "/run/secrets/admin",
		},
		map[string]string{
			"/run/secrets/api":   extractKey + "\n", // openssl rand -base64 48 > file
			"/run/secrets/admin": adminKey + "\r\n", // saved from a Windows editor
		})
	cfg, err := Load(getenv, readFile)
	if err != nil {
		t.Fatal(err)
	}
	if !Has(authWith(t, cfg, extractKey), ScopeExtract) || !Has(authWith(t, cfg, adminKey), ScopeAdmin) {
		t.Error("keys from files not accepted")
	}
	if cfg.Disabled {
		t.Error("Disabled set with keys configured")
	}
}

func TestLoad_FileWinsOverEnvAndSaysSo(t *testing.T) {
	other := strings.Repeat("o", 40)
	getenv, readFile := fakeEnv(
		map[string]string{
			"MERA_API_KEY_FILE": "/k", "MERA_API_KEY": other,
			"MERA_ADMIN_KEY": adminKey,
		},
		map[string]string{"/k": extractKey})
	cfg, err := Load(getenv, readFile)
	if err != nil {
		t.Fatal(err)
	}
	authWith(t, cfg, extractKey)
	notices := strings.Join(cfg.Notices, "\n")
	if !strings.Contains(notices, "both set") {
		t.Errorf("no notice about both sources: %q", notices)
	}
	for _, k := range []string{extractKey, adminKey, other} {
		if strings.Contains(notices, k) {
			t.Error("a notice contains a key")
		}
	}
}

func TestLoad_FailsClosed(t *testing.T) {
	cases := map[string]struct {
		env   map[string]string
		files map[string]string
	}{
		"nothing set":         {map[string]string{}, nil},
		"admin key missing":   {map[string]string{"MERA_API_KEY": extractKey}, nil},
		"service key missing": {map[string]string{"MERA_ADMIN_KEY": adminKey}, nil},
		"key too short":       {map[string]string{"MERA_API_KEY": "short", "MERA_ADMIN_KEY": adminKey}, nil},
		// A _FILE that cannot be read is an error, not a fallback to the env.
		"unreadable file, env set": {map[string]string{
			"MERA_API_KEY_FILE": "/missing", "MERA_API_KEY": extractKey, "MERA_ADMIN_KEY": adminKey}, nil},
		"empty file": {map[string]string{"MERA_API_KEY_FILE": "/k", "MERA_ADMIN_KEY": adminKey},
			map[string]string{"/k": "\n"}},
		"disabled=false is not disabled": {map[string]string{"MERA_AUTH_DISABLED": "false"}, nil},
		"disabled=yes is not a boolean": {map[string]string{
			"MERA_AUTH_DISABLED": "yes", "MERA_API_KEY": extractKey, "MERA_ADMIN_KEY": adminKey}, nil},
		"trust-cf garbage": {map[string]string{
			"MERA_TRUST_CF": "maybe", "MERA_API_KEY": extractKey, "MERA_ADMIN_KEY": adminKey}, nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			getenv, readFile := fakeEnv(tc.env, tc.files)
			cfg, err := Load(getenv, readFile)
			if err == nil {
				t.Fatalf("Load succeeded, want an error (cfg.Auth=%T)", cfg.Auth)
			}
			if cfg.Auth != nil {
				t.Error("an error came with a usable authenticator")
			}
			for _, k := range []string{extractKey, adminKey} {
				if strings.Contains(err.Error(), k) {
					t.Error("error text contains a key")
				}
			}
		})
	}
}

func TestLoad_DisabledIsLoud(t *testing.T) {
	getenv, readFile := fakeEnv(map[string]string{"MERA_AUTH_DISABLED": "true"}, nil)
	cfg, err := Load(getenv, readFile)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Disabled || !IsDisabled(cfg.Auth) {
		t.Fatal("not disabled")
	}
	if !strings.Contains(strings.Join(cfg.Notices, "\n"), "WARNING") {
		t.Errorf("no warning notice: %v", cfg.Notices)
	}
	got, err := cfg.Auth.Authenticate(httptest.NewRequest(http.MethodGet, "/", nil))
	if err != nil || !Has(got, ScopeExtract) || !Has(got, ScopeAdmin) {
		t.Errorf("disabled auth = %v, %v; want every scope", got, err)
	}
}

func TestLoad_TrustCF(t *testing.T) {
	getenv, readFile := fakeEnv(map[string]string{
		"MERA_TRUST_CF": "true", "MERA_API_KEY": extractKey, "MERA_ADMIN_KEY": adminKey}, nil)
	cfg, err := Load(getenv, readFile)
	if err != nil || !cfg.TrustCF {
		t.Errorf("TrustCF = %v, err %v", cfg.TrustCF, err)
	}
}
