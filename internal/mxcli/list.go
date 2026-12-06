// internal/mxcli/list.go
package mxcli

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// UnitSummary is the minimal shape we need from `mxcli show <type> --json`.
//
// Entities are the exception to that shape: `show entities --json` has no
// Module/Name/"Qualified Name" fields, only "Entity" holding the qualified
// name (confirmed on mxcli v0.29.0 and v0.35.0, 2026-12-06). parseUnitList
// fills the three common fields from it, so callers never see the difference.
//
// Correction, logged 2026-12-06: this struct used to assume every type had
// "Qualified Name". For entities it was always empty, so the escape hatch
// asked for `describe entity ""` once per entity and got only warnings.
type UnitSummary struct {
	Module        string `json:"Module"`
	Name          string `json:"Name"`
	QualifiedName string `json:"Qualified Name"`
	Entity        string `json:"Entity"`
}

// DefaultUnitTypes is a starter set worth rendering for a naive,
// no-diff-yet extraction — skips settings/associations/constants/
// enumerations/odata for a first pass since they're lower-value for a
// code review. Extend as needed.
var DefaultUnitTypes = []string{
	"microflow",
	"nanoflow",
	"page",
	"entity",
	"javaaction",
	"workflow",
}

// pluralType maps the singular type Describe expects to the plural type
// show expects — confirmed inconsistent between the two commands.
var pluralType = map[string]string{
	"microflow":   "microflows",
	"nanoflow":    "nanoflows",
	"page":        "pages",
	"entity":      "entities",
	"javaaction":  "javaactions",
	"workflow":    "workflows",
	"association": "associations",
}

// ListUnits enumerates units of one type. unitType is the SINGULAR form
// (matching Describe's convention) — translated internally. module is
// optional: pass "" to list every unit of this type across the whole app,
// or a module name (matching the "Module" field in mxcli's own output,
// e.g. "Administration") to scope the listing to just that module — mxcli
// supports this as an extra positional argument, confirmed against the
// `show`/`list` help text's own examples ("mxcli show -p app.mpr
// microflows MyModule").
func ListUnits(ctx context.Context, mprPath, unitType, module string) ([]UnitSummary, error) {
	plural, ok := pluralType[unitType]
	if !ok {
		return nil, fmt.Errorf("no plural mapping for unit type %q — add it to pluralType", unitType)
	}

	args := []string{"show", "-p", mprPath, plural}
	if module != "" {
		args = append(args, module)
	}
	args = append(args, "--json")

	out, err := run(ctx, 30*time.Second, args...)
	if err != nil {
		return nil, err
	}

	units, err := parseUnitList(out)
	if err != nil {
		return nil, fmt.Errorf("parse mxcli show %s --json output: %w", plural, err)
	}
	return units, nil
}

func parseUnitList(out string) ([]UnitSummary, error) {
	var units []UnitSummary
	if err := json.Unmarshal([]byte(out), &units); err != nil {
		return nil, err
	}
	for i, u := range units {
		if u.QualifiedName == "" && u.Entity != "" {
			u.QualifiedName = u.Entity
			u.Module, u.Name, _ = strings.Cut(u.Entity, ".")
			units[i] = u
		}
	}
	return units, nil
}

// NavigationProfiles returns the names of the app's navigation profiles, e.g.
// "Responsive". One Navigation$NavigationDocument holds all of them, and mx
// diff does not say which profile a change touched ("Added Menu item"), so
// /extract describes each profile on both sides and compares.
//
// Real `mxcli --json -p app.mpr -c "list navigation"` output (v0.35.0,
// 2026-12-06), banner stripped:
//
//	[{"HomePage": "MyFirstModule.Home_Web", "Kind": "Responsive",
//	  "LoginPage": "-", "MenuItems": 2, "Profile": "Responsive", "RoleHomes": 0}]
func NavigationProfiles(ctx context.Context, mprPath string) ([]string, error) {
	out, err := run(ctx, 30*time.Second, "--json", "-p", mprPath, "-c", "list navigation")
	if err != nil {
		return nil, err
	}
	profiles, err := parseNavigationProfiles(out)
	if err != nil {
		return nil, fmt.Errorf("parse mxcli list navigation --json output: %w", err)
	}
	return profiles, nil
}

func parseNavigationProfiles(out string) ([]string, error) {
	var rows []struct {
		Profile string `json:"Profile"`
	}
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(rows))
	for _, r := range rows {
		if r.Profile != "" {
			names = append(names, r.Profile)
		}
	}
	return names, nil
}
