// internal/api/redact.go
package api

import (
	"bytes"
	"encoding/json"
	"strings"
)

// maskedValue replaces a secret in structuralDelta. The entry itself stays,
// so the reviewer still sees THAT a password was set or changed, never what
// it is.
const maskedValue = "***"

// maskSecrets returns mx diff's raw unit object with the value of every
// password property masked, at any depth of changeDetails.
//
// ▶ Why: mx diff reports passwords in plaintext. Real output (mx 11.13.0,
// 2026-12-06), inside Security$ProjectSecurity:
//
//	Modified Security
//	  · Admin password: '1' -> 'N3w-Admin-Passw0rd-XYZ'
//	Modified Demo user 'demo_probe'
//	  · Password: 'DemoPassword1234!' -> 'ChangedPassword5678!'
//
// structuralDelta goes to an LLM, so a secret in it leaves the building.
// mxcli's own MDL already masks the same value (`Password: '***'`), which is
// the precedent followed here. The match is on the property name containing
// "password", case-insensitively, so it covers both names above and any
// future "... password" property, at the cost of possibly masking a harmless
// one. That is the right way round for a secret.
//
// An empty value stays empty, so "set for the first time" and "removed" stay
// visible. If nothing needs masking the input is returned unchanged,
// byte for byte; otherwise it is re-encoded, which sorts object keys.
func maskSecrets(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || !bytes.Contains(bytes.ToLower(raw), []byte("password")) {
		return raw
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // keep numbers exactly as mx wrote them
	var tree any
	if err := dec.Decode(&tree); err != nil {
		// Not JSON we can walk. Dropping it is safer than passing a
		// possible secret through.
		return nil
	}
	if !maskWalk(tree) {
		return raw
	}
	out, err := json.Marshal(tree)
	if err != nil {
		return nil
	}
	return out
}

// maskWalk masks in place and reports whether anything was masked.
func maskWalk(node any) bool {
	changed := false
	switch v := node.(type) {
	case map[string]any:
		if prop, ok := v["property"].(string); ok && strings.Contains(strings.ToLower(prop), "password") {
			for _, k := range []string{"baseValue", "mineValue"} {
				if s, ok := v[k].(string); ok && s != "" && s != maskedValue {
					v[k] = maskedValue
					changed = true
				}
			}
		}
		for _, child := range v {
			if maskWalk(child) {
				changed = true
			}
		}
	case []any:
		for _, child := range v {
			if maskWalk(child) {
				changed = true
			}
		}
	}
	return changed
}
