// internal/api/expand.go
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// ---------------------------------------------------------------------------
// Container units → reviewable units
// ---------------------------------------------------------------------------
//
// mx diff reports per STORAGE unit. For most documents that is also the unit a
// reviewer thinks in (a microflow, a page). For four it is not: a module's
// whole domain model, the project's security, settings and navigation each
// live in one storage unit, so one changed attribute arrives as "the Sales
// domain model was modified". Confirmed by the 2026-12-06 probe (mx 11.13.0).
//
// expandContainerUnits replaces each such plan with the units a finding can
// anchor to: one per changed entity or association, per user role or demo
// user, per navigation profile. Each still carries a structuralDelta, namely
// its own slice of mx diff's changeDetails, and before/after MDL from
// describe.
//
// ▶ Why split rather than concatenate MDL onto the one unit: architecture §2
// makes the ChangeUnit the unit of review. Findings, batching and the UI all
// anchor on it, and "Sales.Order" is something a reviewer can act on where
// "the Sales domain model" is not (decided 2026-12-06).
//
// Degrade, don't fail: anything that cannot be split keeps the original unit,
// without MDL, plus a warning saying why.

const (
	domainModelType     = "DomainModels$DomainModel"
	projectSecurityType = "Security$ProjectSecurity"
	projectSettingsType = "Settings$ProjectSettings"
	navigationType      = "Navigation$NavigationDocument"
)

// expandedTypes are handled by expandContainerUnits. planChangeUnits keeps
// them silent, the same as knownNotDescribable.
var expandedTypes = map[string]bool{
	domainModelType:     true,
	projectSecurityType: true,
	projectSettingsType: true,
	navigationType:      true,
}

// projectLevelNames are fixed display names for the three project-level
// documents. dump-mpr gives them no $QualifiedName, and their container (the
// project) is not in its output, so name resolution always comes back empty.
// That is expected, not a failure, so it gets a name instead of a warning.
var projectLevelNames = map[string]string{
	projectSecurityType: "AppSecurity",
	projectSettingsType: "Settings",
	navigationType:      "Navigation",
}

// changeDetail is one entry of mx diff's changeDetails. Entries come in two
// shapes: an element change ({change, changeDescription, changeDetails}) or a
// property change ({property, baseValue, mineValue}). Raw keeps the entry
// exactly as mx wrote it, so a split unit's structuralDelta is a faithful
// slice and not a re-encoding.
type changeDetail struct {
	Change            string         `json:"change"`
	ChangeDescription string         `json:"changeDescription"`
	OnlyVisualChanges bool           `json:"onlyVisualChanges"`
	Property          string         `json:"property"`
	BaseValue         any            `json:"baseValue"`
	MineValue         any            `json:"mineValue"`
	ChangeDetails     []changeDetail `json:"changeDetails"`

	Raw json.RawMessage `json:"-"`
}

// parseChangeDetails reads the top-level changeDetails of one unit's raw mx
// diff object, keeping each entry's raw bytes.
func parseChangeDetails(raw json.RawMessage) ([]changeDetail, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var unit struct {
		ChangeDetails []json.RawMessage `json:"changeDetails"`
	}
	if err := json.Unmarshal(raw, &unit); err != nil {
		return nil, err
	}
	out := make([]changeDetail, 0, len(unit.ChangeDetails))
	for _, r := range unit.ChangeDetails {
		var cd changeDetail
		if err := json.Unmarshal(r, &cd); err != nil {
			return nil, err
		}
		cd.Raw = r
		out = append(out, cd)
	}
	return out, nil
}

// sliceDelta returns the unit's raw mx diff object with changeDetails
// replaced by just the given entries, so a split unit's structuralDelta has
// the same shape as any other unit's.
func sliceDelta(raw json.RawMessage, entries []changeDetail) json.RawMessage {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return raw
	}
	details := make([]json.RawMessage, len(entries))
	for i, e := range entries {
		details[i] = e.Raw
	}
	b, err := json.Marshal(details)
	if err != nil {
		return raw
	}
	obj["changeDetails"] = b
	out, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return out
}

// renamedFrom returns the element's previous name when its change details
// carry a Name property that changed, e.g. Name: 'Customer' -> 'Client'.
// That property is the only rename signal mx diff gives; the description
// already uses the new name.
func renamedFrom(e changeDetail) (string, bool) {
	for _, p := range e.ChangeDetails {
		if p.Property != "Name" || e.Change != "Modified" {
			continue
		}
		base, _ := p.BaseValue.(string)
		mine, _ := p.MineValue.(string)
		if base != "" && mine != "" && base != mine {
			return base, true
		}
	}
	return "", false
}

// describedElement matches "Kind 'Name'", the shape of every element entry
// seen in real mx diff output: "Entity 'Probe.Client'",
// "Attribute 'Probe.Order.Total'", "Access rule of entity 'Probe.Order'",
// "Demo user 'demo_probe'".
var describedElement = regexp.MustCompile(`^(.+?) '([^']+)'$`)

func splitDescription(desc string) (kind, name string, ok bool) {
	m := describedElement.FindStringSubmatch(desc)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// replaceLastSegment swaps the part after the last "." for newLast:
// ("Probe.Customer", "Client") → "Probe.Client".
func replaceLastSegment(qname, newLast string) string {
	if i := strings.LastIndex(qname, "."); i >= 0 {
		return qname[:i+1] + newLast
	}
	return newLast
}

// expandContainerUnits replaces container plans with their reviewable parts;
// every other plan passes through unchanged, in order.
func expandContainerUnits(ctx context.Context, d Deps, baseMpr, headMpr string, plans []changePlan) ([]changePlan, []string) {
	var out []changePlan
	var warnings []string
	group := 0
	for _, p := range plans {
		var expanded []changePlan
		var warns []string
		switch p.unit.UnitType {
		case domainModelType:
			expanded, warns = expandDomainModel(ctx, d, baseMpr, headMpr, p)
		case projectSecurityType:
			expanded, warns = expandProjectSecurity(p)
		case projectSettingsType:
			expanded = []changePlan{fixedNamePlan(p, "settings", "Settings")}
		case navigationType:
			group++
			expanded, warns = expandNavigation(ctx, d, baseMpr, headMpr, p, group)
		default:
			expanded = []changePlan{p}
		}
		out = append(out, expanded...)
		warnings = append(warnings, warns...)
	}
	return out, warnings
}

// fixedNamePlan describes a project-level document under a fixed name on
// whichever sides it exists.
func fixedNamePlan(p changePlan, mxcliType, name string) changePlan {
	p.mxcliType = mxcliType
	p.unit.QualifiedName = name
	p.unit.Module = ""
	p.unit.QualifiedNameSynthesized = false
	p.baseName, p.headName = name, name
	return p
}

// ---- domain model -----------------------------------------------------------

// domainElement is one entity or association and the change entries that
// belong to it.
type domainElement struct {
	unitType   string // DomainModels$Entity | DomainModels$Association | DomainModels$CrossAssociation
	mxcliType  string // entity | association
	headName   string // the name in the description, the current one
	baseName   string // differs only on a rename
	changeKind string // from the element's own entry; Modified when only its parts changed
	entries    []changeDetail
}

// domainKinds maps the element kinds seen in real mx diff output (2026-12-06)
// to the element that owns the change. A kind ending in " of entity" names
// the owning entity directly; an attribute names its owner by prefix.
var domainKinds = map[string]struct{ unitType, mxcliType string }{
	"Entity":                   {"DomainModels$Entity", "entity"},
	"Association":              {"DomainModels$Association", "association"},
	"Cross-module association": {"DomainModels$CrossAssociation", "association"},
}

func expandDomainModel(ctx context.Context, d Deps, baseMpr, headMpr string, p changePlan) ([]changePlan, []string) {
	switch p.unit.ChangeKind {
	case "Added", "Deleted":
		return enumerateDomainModel(ctx, d, baseMpr, headMpr, p)
	}

	entries, err := parseChangeDetails(p.unit.StructuralDelta)
	if err != nil {
		return []changePlan{p}, []string{fmt.Sprintf(
			"could not read the change details of domain model %s: %v; reported without MDL", p.unit.Module, err)}
	}
	if len(entries) == 0 {
		return []changePlan{p}, nil
	}

	// Pass 1: the elements' own entries, which fix each one's kind and catch
	// renames. In real output a renamed entity's other changes already use
	// the NEW name ("Index of entity 'Probe.Client'" after Customer → Client,
	// 2026-12-06). renamedOwner guards the unobserved case of a child entry
	// using the old name, which would otherwise become a second unit for an
	// entity that no longer exists on head.
	elements := map[string]*domainElement{}
	var order []string
	renamedOwner := map[string]string{} // base name → head name
	add := func(key string, e *domainElement) *domainElement {
		if existing, ok := elements[key]; ok {
			return existing
		}
		elements[key] = e
		order = append(order, key)
		return e
	}
	var children, residual []changeDetail
	unknownKinds := map[string]bool{}

	for _, e := range entries {
		if e.OnlyVisualChanges {
			continue // a moved box on the diagram: nothing to review
		}
		kind, name, ok := splitDescription(e.ChangeDescription)
		if !ok {
			residual = append(residual, e)
			continue
		}
		if k, isElement := domainKinds[kind]; isElement {
			el := add(k.mxcliType+":"+name, &domainElement{
				unitType: k.unitType, mxcliType: k.mxcliType,
				headName: name, baseName: name, changeKind: e.Change,
			})
			el.changeKind = e.Change
			el.entries = append(el.entries, e)
			if old, renamed := renamedFrom(e); renamed {
				el.baseName = replaceLastSegment(name, old)
				renamedOwner[el.baseName] = name
			}
			continue
		}
		children = append(children, e)
	}

	// Pass 2: attributes, access rules, indexes, event handlers, validation
	// rules — each grouped under its entity.
	for _, e := range children {
		kind, name, _ := splitDescription(e.ChangeDescription)
		var owner string
		switch {
		case kind == "Attribute":
			if i := strings.LastIndex(name, "."); i > 0 {
				owner = name[:i]
			}
		case strings.HasSuffix(kind, " of entity"):
			owner = name
		}
		if owner == "" {
			residual = append(residual, e)
			unknownKinds[kind] = true
			continue
		}
		if head, ok := renamedOwner[owner]; ok {
			owner = head
		}
		el := add("entity:"+owner, &domainElement{
			unitType: "DomainModels$Entity", mxcliType: "entity",
			headName: owner, baseName: owner, changeKind: "Modified",
		})
		el.entries = append(el.entries, e)
	}

	var out []changePlan
	for _, key := range order {
		el := elements[key]
		u := p.unit
		u.UnitType = el.unitType
		u.QualifiedName = el.headName
		u.Module = moduleOfName(el.headName)
		u.QualifiedNameSynthesized = false
		u.PreviousQualifiedName = ""
		if el.baseName != el.headName {
			u.PreviousQualifiedName = el.baseName
		}
		u.ChangeKind = el.changeKind
		u.StructuralDelta = sliceDelta(p.unit.StructuralDelta, el.entries)

		np := changePlan{unit: u, mxcliType: el.mxcliType, baseName: el.baseName, headName: el.headName}
		if u.ChangeKind == "Added" {
			np.baseName = ""
		}
		if u.ChangeKind == "Deleted" {
			np.headName = ""
		}
		out = append(out, np)
	}

	var warnings []string
	if len(residual) > 0 {
		// Keep what could not be placed on the original unit, without MDL,
		// so it still reaches the reviewer.
		u := p.unit
		u.StructuralDelta = sliceDelta(p.unit.StructuralDelta, residual)
		out = append(out, changePlan{unit: u})
		for k := range unknownKinds {
			warnings = append(warnings, fmt.Sprintf(
				"unrecognised domain model change %q in %s — reported on the domain model unit without MDL; "+
					"add it to expandDomainModel", k, p.unit.Module))
		}
	}
	return out, warnings
}

// enumerateDomainModel handles a domain model that was added or deleted with
// its module. mx diff gives such a unit no changeDetails at all (confirmed
// 2026-12-06), so its entities and associations are listed from the side
// where the module exists. That is a full listing, but only of a module that
// is entirely new or entirely gone, so every element in it is part of the
// change.
func enumerateDomainModel(ctx context.Context, d Deps, baseMpr, headMpr string, p changePlan) ([]changePlan, []string) {
	module := p.unit.Module
	if module == "" {
		return []changePlan{p}, []string{"a domain model was " + strings.ToLower(p.unit.ChangeKind) +
			" but its module could not be named; reported without MDL"}
	}
	mpr := headMpr
	if p.unit.ChangeKind == "Deleted" {
		mpr = baseMpr
	}

	var out []changePlan
	var warnings []string
	for _, kind := range []struct{ mxcliType, unitType string }{
		{"entity", "DomainModels$Entity"},
		{"association", "DomainModels$Association"},
	} {
		listed, err := d.ListUnits(ctx, mpr, kind.mxcliType, module)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("could not list %s units of %s domain model %s: %v",
				kind.mxcliType, strings.ToLower(p.unit.ChangeKind), module, err))
			continue
		}
		for _, l := range listed {
			if l.QualifiedName == "" {
				continue
			}
			u := p.unit
			u.UnitType = kind.unitType
			u.QualifiedName = l.QualifiedName
			u.Module = moduleOfName(l.QualifiedName)
			u.QualifiedNameSynthesized = false
			u.StructuralDelta = nil // mx diff has no details for this unit
			np := changePlan{unit: u, mxcliType: kind.mxcliType}
			if p.unit.ChangeKind == "Added" {
				np.headName = l.QualifiedName
			} else {
				np.baseName = l.QualifiedName
			}
			out = append(out, np)
		}
	}
	if len(out) == 0 && len(warnings) > 0 {
		return []changePlan{p}, warnings
	}
	return out, warnings
}

// ---- project security ------------------------------------------------------

// securityKinds are the element entries seen inside Security$ProjectSecurity
// (2026-12-06): "User role 'ProbeRole'", "Demo user 'demo_probe'".
var securityKinds = map[string]struct{ unitType, mxcliType string }{
	"User role": {"Security$UserRole", "userrole"},
	"Demo user": {"Security$DemoUser", "demouser"},
}

// expandProjectSecurity gives every changed user role and demo user its own
// unit. Everything else in the document (security level, admin user,
// password policy, guest access) goes on one AppSecurity unit, described with
// `appsecurity`, which renders a plain-text summary rather than MDL.
func expandProjectSecurity(p changePlan) ([]changePlan, []string) {
	if p.unit.ChangeKind != "Modified" {
		return []changePlan{fixedNamePlan(p, "appsecurity", "AppSecurity")}, nil
	}
	entries, err := parseChangeDetails(p.unit.StructuralDelta)
	if err != nil || len(entries) == 0 {
		var warnings []string
		if err != nil {
			warnings = append(warnings, "could not read the change details of project security: "+err.Error())
		}
		return []changePlan{fixedNamePlan(p, "appsecurity", "AppSecurity")}, warnings
	}

	var out []changePlan
	var rest []changeDetail
	for _, e := range entries {
		kind, name, ok := splitDescription(e.ChangeDescription)
		k, known := securityKinds[kind]
		if !ok || !known {
			rest = append(rest, e)
			continue
		}
		baseName, headName := name, name
		if old, renamed := renamedFrom(e); renamed {
			baseName = old
		}
		u := p.unit
		u.UnitType = k.unitType
		u.QualifiedName = name
		u.Module = ""
		u.QualifiedNameSynthesized = false
		u.PreviousQualifiedName = ""
		if baseName != headName {
			u.PreviousQualifiedName = baseName
		}
		u.ChangeKind = e.Change
		u.StructuralDelta = sliceDelta(p.unit.StructuralDelta, []changeDetail{e})
		np := changePlan{unit: u, mxcliType: k.mxcliType, baseName: baseName, headName: headName}
		if e.Change == "Added" {
			np.baseName = ""
		}
		if e.Change == "Deleted" {
			np.headName = ""
		}
		out = append(out, np)
	}
	if len(rest) > 0 {
		np := fixedNamePlan(p, "appsecurity", "AppSecurity")
		np.unit.StructuralDelta = sliceDelta(p.unit.StructuralDelta, rest)
		out = append(out, np)
	}
	return out, nil
}

// ---- navigation -------------------------------------------------------------

// expandNavigation plans one unit per navigation profile that exists on
// either side. mx diff does not say which profile changed ("Added Menu
// item"), so every profile is described and describeChangeUnits drops those
// whose MDL came out identical. When none differs, the original unit is
// reported instead (the group's fallback), so the change is never lost.
func expandNavigation(ctx context.Context, d Deps, baseMpr, headMpr string, p changePlan, group int) ([]changePlan, []string) {
	fallback := fixedNamePlan(p, "", "Navigation")

	var warnings []string
	listSide := func(mpr, side string) (map[string]bool, bool) {
		names, err := d.NavigationProfiles(ctx, mpr)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("could not list %s navigation profiles: %v", side, err))
			return nil, false
		}
		set := map[string]bool{}
		for _, n := range names {
			set[n] = true
		}
		return set, true
	}
	baseProfiles, okBase := listSide(baseMpr, "base")
	headProfiles, okHead := listSide(headMpr, "head")
	if !okBase || !okHead {
		return []changePlan{fallback}, warnings
	}

	var names []string
	for n := range headProfiles {
		names = append(names, n)
	}
	for n := range baseProfiles {
		if !headProfiles[n] {
			names = append(names, n)
		}
	}
	sort.Strings(names)

	var out []changePlan
	for _, n := range names {
		u := p.unit
		u.UnitType = "Navigation$NavigationProfile"
		u.QualifiedName = n
		u.Module = ""
		u.QualifiedNameSynthesized = false
		np := changePlan{unit: u, mxcliType: "navigation", baseName: n, headName: n,
			group: group, dropIfUnchanged: true}
		switch {
		case !baseProfiles[n]:
			np.unit.ChangeKind, np.baseName, np.dropIfUnchanged = "Added", "", false
		case !headProfiles[n]:
			np.unit.ChangeKind, np.headName, np.dropIfUnchanged = "Deleted", "", false
		default:
			np.unit.ChangeKind = "Modified"
		}
		out = append(out, np)
	}
	if len(out) == 0 {
		return []changePlan{fallback}, warnings
	}
	fb := fallback.unit
	out[0].fallback = &fb
	return out, warnings
}

// filterUnchanged drops units planned with dropIfUnchanged whose before and
// after MDL came out identical, then restores each group's fallback unit if
// every unit of that group was dropped.
func filterUnchanged(plans []changePlan, units []changeUnit) []changeUnit {
	kept := make([]changeUnit, 0, len(units))
	groupKept := map[int]bool{}
	fallbacks := map[int]*changeUnit{}
	for i, p := range plans {
		if p.fallback != nil {
			fallbacks[p.group] = p.fallback
		}
		u := units[i]
		if p.dropIfUnchanged && u.BeforeMdl != "" && u.BeforeMdl == u.AfterMdl {
			continue
		}
		if p.group != 0 {
			groupKept[p.group] = true
		}
		kept = append(kept, u)
	}
	for g, fb := range fallbacks {
		if !groupKept[g] {
			u := *fb
			u.TokenEstimate = tokenEstimate(string(u.StructuralDelta))
			kept = append(kept, u)
		}
	}
	return kept
}

// ---- small helpers ----------------------------------------------------------

func moduleOfName(qname string) string {
	module, _, _ := strings.Cut(qname, ".")
	return module
}
