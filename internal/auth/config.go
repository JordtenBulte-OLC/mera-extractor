// internal/auth/config.go
package auth

import (
	"fmt"
	"strconv"
	"strings"
)

// Config is what main needs from the environment to protect the API.
type Config struct {
	Auth Authenticator

	// Disabled is true when MERA_AUTH_DISABLED=true chose AllowAll.
	Disabled bool

	// TrustCF: take the client IP from CF-Connecting-IP for logging. Only true
	// behind Cloudflare. Anywhere else that header is whatever the caller
	// typed.
	TrustCF bool

	// Notices are startup log lines for main to print. They never contain a key.
	Notices []string
}

// Load reads the auth configuration. getenv and readFile are injected
// (os.Getenv, os.ReadFile in main) so tests cover the real loader, not a copy.
//
// Order per key: MERA_<X>_FILE (a path, for Docker secrets), then MERA_<X>.
//
// Fail closed: a missing or too-short key is an error, and main exits on it.
// The only way to run without keys is MERA_AUTH_DISABLED=true, meant for local
// Studio Pro F5 runs.
//
// ▶ Why fail closed: the dangerous failure is a container redeployed
// without its env file that comes up happily serving /extract to the
// internet. Refusing to start is loud; serving without auth is silent.
func Load(getenv func(string) string, readFile func(string) ([]byte, error)) (Config, error) {
	var cfg Config

	trustCF, err := parseBoolEnv(getenv, "MERA_TRUST_CF")
	if err != nil {
		return Config{}, err
	}
	cfg.TrustCF = trustCF

	off, err := parseBoolEnv(getenv, "MERA_AUTH_DISABLED")
	if err != nil {
		return Config{}, err
	}
	if off {
		cfg.Auth = AllowAll()
		cfg.Disabled = true
		cfg.Notices = append(cfg.Notices,
			"WARNING: AUTHENTICATION IS DISABLED (MERA_AUTH_DISABLED=true). Every endpoint is open to anyone who can reach this port.",
			"WARNING: this is for local Studio Pro runs only. Never expose this process to a network you do not control.")
		return cfg, nil
	}

	extract, note, err := loadKey(getenv, readFile, "MERA_API_KEY")
	if err != nil {
		return Config{}, err
	}
	if note != "" {
		cfg.Notices = append(cfg.Notices, note)
	}
	admin, note, err := loadKey(getenv, readFile, "MERA_ADMIN_KEY")
	if err != nil {
		return Config{}, err
	}
	if note != "" {
		cfg.Notices = append(cfg.Notices, note)
	}

	keys, err := NewStaticKeys(extract, admin)
	if err != nil {
		return Config{}, err
	}
	cfg.Auth = keys
	cfg.Notices = append(cfg.Notices, "auth: static bearer keys loaded (extract, admin)")
	return cfg, nil
}

// loadKey returns the key named by name, from name_FILE first. The note says
// where the key came from when both sources were set, since the env value is
// then silently unused.
func loadKey(getenv func(string) string, readFile func(string) ([]byte, error), name string) ([]byte, string, error) {
	fileVar := name + "_FILE"
	if path := getenv(fileVar); path != "" {
		b, err := readFile(path)
		if err != nil {
			// Not a fallback to the plain variable: a _FILE that was set but
			// cannot be read is a broken deployment, and saying so beats
			// quietly running on whatever key happens to be in the env.
			return nil, "", fmt.Errorf("%s=%s: %w", fileVar, path, err)
		}
		key := trimTrailingNewline(b)
		if len(key) == 0 {
			return nil, "", fmt.Errorf("%s=%s: file is empty", fileVar, path)
		}
		note := ""
		if getenv(name) != "" {
			note = fmt.Sprintf("auth: %s and %s are both set; using the file", fileVar, name)
		}
		return key, note, nil
	}
	if v := getenv(name); v != "" {
		return []byte(v), "", nil
	}
	return nil, "", fmt.Errorf("%s (or %s) is not set; refusing to start without it. "+
		"Set MERA_AUTH_DISABLED=true for a local run without authentication", name, fileVar)
}

// trimTrailingNewline drops one trailing "\n" or "\r\n", which is what
// `openssl rand -base64 48 > file` and most editors leave. Nothing else is
// trimmed: a key is bytes, and guessing at more whitespace would accept a
// different key than the one MERA sends.
func trimTrailingNewline(b []byte) []byte {
	s := string(b)
	if t, ok := strings.CutSuffix(s, "\r\n"); ok {
		return []byte(t)
	}
	return []byte(strings.TrimSuffix(s, "\n"))
}

// parseBoolEnv treats unset as false and anything strconv.ParseBool rejects
// as an error rather than false. MERA_AUTH_DISABLED=yes should fail loudly,
// not be read as "auth on" by one person and "auth off" by the next.
func parseBoolEnv(getenv func(string) string, name string) (bool, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return false, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s=%q is not a boolean (use true or false)", name, v)
	}
	return b, nil
}
