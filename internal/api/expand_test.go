// internal/api/expand_test.go
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"sort"
	"strings"
	"testing"

	"mera-extractor/internal/mx"
	"mera-extractor/internal/mxcli"
)

// loadRealDiff reads a captured mx diff (BOM included) into the shape
// mx.Diff returns, Raw per unit and all.
func loadRealDiff(t *testing.T, path string) []mx.UnitDifference {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		UnitDifferences []json.RawMessage `json:"unitDifferences"`
	}
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &file); err != nil {
		t.Fatal(err)
	}
	out := make([]mx.UnitDifference, 0, len(file.UnitDifferences))
	for _, raw := range file.UnitDifferences {
		var ud mx.UnitDifference
		if err := json.Unmarshal(raw, &ud); err != nil {
			t.Fatal(err)
		}
		ud.Raw = raw
		out = append(out, ud)
	}
	return out
}

// namesFor names every unit in a real diff the way dump-mpr would: a domain
// model gets its synthesized "<Module>.domainModel" name, project-level
// documents get nothing (they never resolve), anything else a placeholder.
func namesFor(diffs []mx.UnitDifference, domainModelModule func(mx.UnitDifference) string) map[string]mx.ResolvedUnit {
	names := map[string]mx.ResolvedUnit{}
	for i, ud := range diffs {
		switch {
		case ud.Type == domainModelType:
			m := domainModelModule(ud)
			names[ud.ID] = mx.ResolvedUnit{ID: ud.ID, Type: ud.Type, QualifiedName: m + ".domainModel",
				Module: m, QualifiedNameSynthesized: true}
		case projectLevelNames[ud.Type] != "":
			// unresolvable, as in real dump-mpr output
		default:
			n := "Probe.Unit" + string(rune('A'+i))
			names[ud.ID] = mx.ResolvedUnit{ID: ud.ID, Type: ud.Type, QualifiedName: n, Module: "Probe"}
		}
	}
	return names
}

func unitsByName(resp extractResponse) map[string]changeUnit {
	out := map[string]changeUnit{}
	for _, u := range resp.ChangeUnits {
		out[u.QualifiedName] = u
	}
	return out
}

// describedOn lists "<side>:<type>:<name>" for every describe call.
func (h *harness) describedOn() []string {
	var out []string
	for _, c := range h.describeCalls {
		side := "head"
		if c.MprPath == h.baseMpr {
			side = "base"
		}
		out = append(out, side+":"+c.UnitType+":"+c.QualifiedName)
	}
	sort.Strings(out)
	return out
}

func wantUnit(t *testing.T, units map[string]changeUnit, name, unitType, kind string) changeUnit {
	t.Helper()
	u, ok := units[name]
	if !ok {
		t.Fatalf("no unit %q; have %v", name, keys(units))
	}
	if u.UnitType != unitType || u.ChangeKind != kind {
		t.Errorf("%s: type=%s kind=%s, want %s %s", name, u.UnitType, u.ChangeKind, unitType, kind)
	}
	return u
}

func keys(m map[string]changeUnit) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ---- domain model -----------------------------------------------------------

// The 2026-12-06 probe's third round: a modified and a renamed attribute, an
// index, documentation, an event handler and an access rule, a deleted and an
// added entity, a new association, an entity rename, and a moved entity.
func TestExpand_DomainModelEditsBecomeOneUnitPerElement(t *testing.T) {
	h := newHarness(t)
	diffs := loadRealDiff(t, "testdata/diff-probe-domainmodel-edits.json")
	h.setDiff(diffs...)
	names := namesFor(diffs, func(mx.UnitDifference) string { return "Probe" })
	h.setNames(names, names)
	resp := decodeExtract(t, h.postDefault())

	if len(resp.Warnings) != 0 {
		t.Errorf("warnings = %v", resp.Warnings)
	}
	units := unitsByName(resp)

	wantUnit(t, units, "Probe.EmployeeRow", "DomainModels$Entity", "Deleted")
	wantUnit(t, units, "Probe.Invoice", "DomainModels$Entity", "Added")
	wantUnit(t, units, "Probe.Invoice_Order", "DomainModels$Association", "Added")
	order := wantUnit(t, units, "Probe.Order", "DomainModels$Entity", "Modified")
	client := wantUnit(t, units, "Probe.Client", "DomainModels$Entity", "Modified")

	if client.PreviousQualifiedName != "Probe.Customer" {
		t.Errorf("rename: previousQualifiedName = %q, want Probe.Customer", client.PreviousQualifiedName)
	}
	if client.Module != "Probe" {
		t.Errorf("module = %q", client.Module)
	}
	// The index and event handler belong to the renamed entity.
	delta := string(client.StructuralDelta)
	for _, want := range []string{"Index of entity 'Probe.Client'", "Event handler of entity 'Probe.Client'"} {
		if !strings.Contains(delta, want) {
			t.Errorf("Probe.Client's structuralDelta lacks %q", want)
		}
	}
	if strings.Contains(delta, "Probe.Order") {
		t.Error("Probe.Client's structuralDelta must not carry another entity's changes")
	}
	// Order: two attribute changes and an access rule. Its position move is
	// visual only and must not be there.
	delta = string(order.StructuralDelta)
	for _, want := range []string{"Attribute 'Probe.Order.GrandTotal'", "Attribute 'Probe.Order.Name'", "Access rule of entity 'Probe.Order'"} {
		if !strings.Contains(delta, want) {
			t.Errorf("Probe.Order's structuralDelta lacks %q", want)
		}
	}
	if strings.Contains(delta, "Location") {
		t.Error("a visual-only move must be dropped")
	}
	if _, stillThere := units["Probe.domainModel"]; stillThere {
		t.Error("the container unit must be replaced, not kept alongside")
	}

	want := []string{
		"base:entity:Probe.Customer", // a rename is described by each side's own name
		"base:entity:Probe.EmployeeRow",
		"base:entity:Probe.Order",
		"head:association:Probe.Invoice_Order",
		"head:entity:Probe.Client",
		"head:entity:Probe.Invoice",
		"head:entity:Probe.Order",
	}
	got := h.describedOn()
	// The microflow added in the same commit is described too; leave it out.
	var dm []string
	for _, g := range got {
		if strings.Contains(g, ":entity:") || strings.Contains(g, ":association:") {
			dm = append(dm, g)
		}
	}
	if strings.Join(dm, "\n") != strings.Join(want, "\n") {
		t.Errorf("describe calls:\n%s\nwant:\n%s", strings.Join(dm, "\n"), strings.Join(want, "\n"))
	}
	if client.AfterMdl == "" || client.BeforeMdl == "" || client.TokenEstimate == 0 {
		t.Errorf("a modified entity needs both MDLs and a token estimate: %+v", client)
	}
}

// Round four: a new module (its domain model arrives Added, with no change
// details), plus a generalization, a cross-module association, a validation
// rule, a deleted attribute and a deleted association in the existing module.
func TestExpand_NewModuleIsListedAndExistingModuleIsSplit(t *testing.T) {
	h := newHarness(t)
	diffs := loadRealDiff(t, "testdata/diff-probe-domainmodel-newmodule.json")
	h.setDiff(diffs...)
	module := func(ud mx.UnitDifference) string {
		if ud.Change == "Added" {
			return "Other"
		}
		return "Probe"
	}
	names := namesFor(diffs, module)
	h.setNames(names, names)

	var listed []string
	h.srv.Deps.ListUnits = func(ctx context.Context, mprPath, unitType, mod string) ([]mxcli.UnitSummary, error) {
		side := "head"
		if mprPath == h.baseMpr {
			side = "base"
		}
		listed = append(listed, side+":"+unitType+":"+mod)
		switch unitType {
		case "entity":
			return []mxcli.UnitSummary{{QualifiedName: "Other.Part"}, {QualifiedName: "Other.Thing"}}, nil
		case "association":
			return []mxcli.UnitSummary{{QualifiedName: "Other.Thing_Part"}}, nil
		}
		return nil, nil
	}
	resp := decodeExtract(t, h.postDefault())
	if len(resp.Warnings) != 0 {
		t.Errorf("warnings = %v", resp.Warnings)
	}
	units := unitsByName(resp)

	if strings.Join(listed, ",") != "head:entity:Other,head:association:Other" {
		t.Errorf("listing calls = %v, want the new module listed on head only", listed)
	}
	for _, n := range []string{"Other.Part", "Other.Thing"} {
		if u := wantUnit(t, units, n, "DomainModels$Entity", "Added"); u.AfterMdl == "" || u.BeforeMdl != "" {
			t.Errorf("%s: an added entity has after MDL only: %+v", n, u)
		}
	}
	wantUnit(t, units, "Other.Thing_Part", "DomainModels$Association", "Added")

	wantUnit(t, units, "Probe.SpecialOrder", "DomainModels$Entity", "Added")
	wantUnit(t, units, "Probe.Order_Customer", "DomainModels$Association", "Deleted")
	wantUnit(t, units, "Probe.Order_Thing", "DomainModels$CrossAssociation", "Added")
	// A deleted attribute and a changed access rule: the entity is Modified.
	wantUnit(t, units, "Probe.Order", "DomainModels$Entity", "Modified")
	inv := wantUnit(t, units, "Probe.Invoice", "DomainModels$Entity", "Modified")
	if !strings.Contains(string(inv.StructuralDelta), "Validation rule of entity 'Probe.Invoice'") {
		t.Error("the validation rule belongs to Probe.Invoice")
	}
}

func TestExpand_DeletedModuleIsListedOnBase(t *testing.T) {
	h := newHarness(t)
	diffs := loadRealDiff(t, "testdata/diff-probe-domainmodel-deletedmodule.json")
	h.setDiff(diffs...)
	module := func(ud mx.UnitDifference) string {
		if ud.Change == "Deleted" {
			return "Other"
		}
		return "Probe"
	}
	names := namesFor(diffs, module)
	h.setNames(names, names)
	var listedOn []string
	h.srv.Deps.ListUnits = func(ctx context.Context, mprPath, unitType, mod string) ([]mxcli.UnitSummary, error) {
		listedOn = append(listedOn, mprPath)
		if unitType == "entity" {
			return []mxcli.UnitSummary{{QualifiedName: "Other.Thing"}}, nil
		}
		return nil, nil
	}
	resp := decodeExtract(t, h.postDefault())
	units := unitsByName(resp)

	for _, p := range listedOn {
		if p != h.baseMpr {
			t.Errorf("a deleted module must be listed on base, got %s", p)
		}
	}
	if u := wantUnit(t, units, "Other.Thing", "DomainModels$Entity", "Deleted"); u.BeforeMdl == "" || u.AfterMdl != "" {
		t.Errorf("a deleted entity has before MDL only: %+v", u)
	}
	wantUnit(t, units, "Probe.Order_Thing", "DomainModels$CrossAssociation", "Deleted")
}

func TestExpand_UnknownDomainChangeKindStaysOnTheContainerWithAWarning(t *testing.T) {
	h := newHarness(t)
	raw := json.RawMessage(`{"type":"DomainModels$DomainModel","id":"dm","change":"Modified","changeDetails":[
		{"onlyVisualChanges":false,"change":"Added","changeDescription":"Entity 'Sales.Order'","changeDetails":[]},
		{"onlyVisualChanges":false,"change":"Added","changeDescription":"Annotation 'note'","changeDetails":[]}]}`)
	h.setDiff(mx.UnitDifference{Type: domainModelType, ID: "dm", Change: "Modified", Raw: raw})
	names := map[string]mx.ResolvedUnit{"dm": {ID: "dm", QualifiedName: "Sales.domainModel", Module: "Sales"}}
	h.setNames(names, names)
	resp := decodeExtract(t, h.postDefault())
	units := unitsByName(resp)

	wantUnit(t, units, "Sales.Order", "DomainModels$Entity", "Added")
	rest := wantUnit(t, units, "Sales.domainModel", domainModelType, "Modified")
	if !strings.Contains(string(rest.StructuralDelta), "Annotation") || strings.Contains(string(rest.StructuralDelta), "Sales.Order") {
		t.Errorf("the leftover unit carries only what could not be placed: %s", rest.StructuralDelta)
	}
	if !hasWarning(resp, `"Annotation"`) {
		t.Errorf("an unknown change kind needs a warning naming it, got %v", resp.Warnings)
	}
}

func TestExpand_NewDomainModelWithoutAModuleNameIsKeptWithAWarning(t *testing.T) {
	h := newHarness(t)
	h.setDiff(mx.UnitDifference{Type: domainModelType, ID: "dm", Change: "Added"})
	h.setNames(map[string]mx.ResolvedUnit{}, map[string]mx.ResolvedUnit{})
	resp := decodeExtract(t, h.postDefault())
	if len(resp.ChangeUnits) != 1 || resp.ChangeUnits[0].UnitType != domainModelType {
		t.Fatalf("the original unit must survive: %+v", resp.ChangeUnits)
	}
	if !hasWarning(resp, "module could not be named") {
		t.Errorf("warnings = %v", resp.Warnings)
	}
	if h.listUnitsCalls != 0 {
		t.Error("nothing can be listed without a module name")
	}
}

// ---- project-level documents ------------------------------------------------

// The probe's second round changed settings (after-startup microflow),
// navigation (a menu item) and security (a demo user), among other things.
func TestExpand_ProjectLevelDocuments(t *testing.T) {
	h := newHarness(t)
	diffs := loadRealDiff(t, "testdata/diff-probe-edits.json")
	h.setDiff(diffs...)
	names := namesFor(diffs, func(mx.UnitDifference) string { return "Probe" })
	h.setNames(names, names)
	h.srv.Deps.NavigationProfiles = func(ctx context.Context, mprPath string) ([]string, error) {
		return []string{"Responsive"}, nil
	}
	h.srv.Deps.Describe = func(ctx context.Context, req mxcli.DescribeRequest) (string, error) {
		h.mu.Lock()
		h.describeCalls = append(h.describeCalls, describeCall{req.MprPath, req.UnitType, req.QualifiedName})
		h.mu.Unlock()
		if req.UnitType == "navigation" && req.MprPath == h.headMpr {
			return "navigation with the new menu item", nil
		}
		return "MDL(" + req.QualifiedName + ")", nil
	}
	resp := decodeExtract(t, h.postDefault())
	for _, w := range resp.Warnings {
		if strings.Contains(w, "could not resolve") {
			t.Errorf("project-level documents are never resolvable and must not warn: %s", w)
		}
	}
	units := unitsByName(resp)

	settings := wantUnit(t, units, "Settings", projectSettingsType, "Modified")
	if settings.BeforeMdl == "" || settings.AfterMdl == "" || settings.Module != "" {
		t.Errorf("settings: %+v", settings)
	}
	demo := wantUnit(t, units, "demo_probe", "Security$DemoUser", "Added")
	if demo.AfterMdl == "" || demo.BeforeMdl != "" {
		t.Errorf("an added demo user has after MDL only: %+v", demo)
	}
	nav := wantUnit(t, units, "Responsive", "Navigation$NavigationProfile", "Modified")
	if nav.BeforeMdl == nav.AfterMdl {
		t.Error("the changed profile should carry both versions")
	}
	if _, ok := units["Navigation"]; ok {
		t.Error("the fallback unit must not appear when a profile changed")
	}
	if _, ok := units["AppSecurity"]; ok {
		t.Error("every security change in this diff is a demo user; no AppSecurity unit expected")
	}

	got := strings.Join(h.describedOn(), "\n")
	for _, want := range []string{
		"base:settings:Settings", "head:settings:Settings",
		"head:demouser:demo_probe",
		"base:navigation:Responsive", "head:navigation:Responsive",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing describe %s in:\n%s", want, got)
		}
	}
}

func TestExpand_UnchangedNavigationProfilesFallBackToTheOriginalUnit(t *testing.T) {
	h := newHarness(t)
	h.setDiff(mx.UnitDifference{Type: navigationType, ID: "nav", Change: "Modified",
		Raw: json.RawMessage(`{"type":"Navigation$NavigationDocument","changeDetails":[{"change":"Added","changeDescription":"Menu item"}]}`)})
	h.setNames(map[string]mx.ResolvedUnit{}, map[string]mx.ResolvedUnit{})
	h.srv.Deps.NavigationProfiles = func(ctx context.Context, mprPath string) ([]string, error) {
		return []string{"Responsive", "Phone"}, nil
	}
	// The harness's Describe returns the same text for both sides.
	resp := decodeExtract(t, h.postDefault())

	if len(resp.ChangeUnits) != 1 {
		t.Fatalf("want only the fallback unit, got %+v", resp.ChangeUnits)
	}
	u := resp.ChangeUnits[0]
	if u.QualifiedName != "Navigation" || u.UnitType != navigationType || u.AfterMdl != "" {
		t.Errorf("fallback = %+v", u)
	}
	if !strings.Contains(string(u.StructuralDelta), "Menu item") {
		t.Error("the fallback keeps mx diff's details so the change is not lost")
	}
}

func TestExpand_AddedAndRemovedNavigationProfiles(t *testing.T) {
	h := newHarness(t)
	h.setDiff(mx.UnitDifference{Type: navigationType, ID: "nav", Change: "Modified"})
	h.setNames(map[string]mx.ResolvedUnit{}, map[string]mx.ResolvedUnit{})
	h.srv.Deps.NavigationProfiles = func(ctx context.Context, mprPath string) ([]string, error) {
		if mprPath == h.baseMpr {
			return []string{"Responsive", "Phone"}, nil
		}
		return []string{"Responsive", "Tablet"}, nil
	}
	resp := decodeExtract(t, h.postDefault())
	units := unitsByName(resp)

	wantUnit(t, units, "Tablet", "Navigation$NavigationProfile", "Added")
	wantUnit(t, units, "Phone", "Navigation$NavigationProfile", "Deleted")
	if _, ok := units["Responsive"]; ok {
		t.Error("an unchanged profile must be dropped")
	}
	if _, ok := units["Navigation"]; ok {
		t.Error("no fallback when a profile was added or removed")
	}
}

func TestExpand_NavigationListingFailureKeepsTheOriginalUnit(t *testing.T) {
	h := newHarness(t)
	h.setDiff(mx.UnitDifference{Type: navigationType, ID: "nav", Change: "Modified"})
	h.setNames(map[string]mx.ResolvedUnit{}, map[string]mx.ResolvedUnit{})
	h.srv.Deps.NavigationProfiles = func(ctx context.Context, mprPath string) ([]string, error) {
		return nil, os.ErrNotExist
	}
	resp := decodeExtract(t, h.postDefault())
	if len(resp.ChangeUnits) != 1 || resp.ChangeUnits[0].QualifiedName != "Navigation" {
		t.Fatalf("units = %+v", resp.ChangeUnits)
	}
	if !hasWarning(resp, "navigation profiles") {
		t.Errorf("warnings = %v", resp.Warnings)
	}
}

func TestExpand_ProjectSecurityRestGoesToAppSecurity(t *testing.T) {
	h := newHarness(t)
	raw := json.RawMessage(`{"type":"Security$ProjectSecurity","change":"Modified","changeDetails":[
		{"onlyVisualChanges":false,"change":"Modified","changeDescription":"User role 'Clerk'","changeDetails":[
			{"property":"Name","onlyVisualChanges":false,"baseValue":"User","mineValue":"Clerk"}]},
		{"property":"Security level","onlyVisualChanges":false,"baseValue":"Prototype","mineValue":"Production"}]}`)
	h.setDiff(mx.UnitDifference{Type: projectSecurityType, ID: "sec", Change: "Modified", Raw: raw})
	h.setNames(map[string]mx.ResolvedUnit{}, map[string]mx.ResolvedUnit{})
	resp := decodeExtract(t, h.postDefault())
	units := unitsByName(resp)

	role := wantUnit(t, units, "Clerk", "Security$UserRole", "Modified")
	if role.PreviousQualifiedName != "User" {
		t.Errorf("renamed role: previous = %q, want User", role.PreviousQualifiedName)
	}
	app := wantUnit(t, units, "AppSecurity", projectSecurityType, "Modified")
	if !strings.Contains(string(app.StructuralDelta), "Security level") || strings.Contains(string(app.StructuralDelta), "Clerk") {
		t.Errorf("AppSecurity carries the rest only: %s", app.StructuralDelta)
	}
	got := strings.Join(h.describedOn(), "\n")
	for _, want := range []string{"base:userrole:User", "head:userrole:Clerk", "base:appsecurity:AppSecurity", "head:appsecurity:AppSecurity"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing describe %s in:\n%s", want, got)
		}
	}
}

// Not seen in real output (children of a renamed entity used its new name in
// the probe), but if a child names the OLD owner it must still land on the
// renamed entity rather than on a second unit that head no longer has.
func TestExpand_ChildNamingTheOldOwnerJoinsTheRenamedEntity(t *testing.T) {
	h := newHarness(t)
	raw := json.RawMessage(`{"type":"DomainModels$DomainModel","id":"dm","change":"Modified","changeDetails":[
		{"onlyVisualChanges":false,"change":"Modified","changeDescription":"Entity 'Sales.Client'","changeDetails":[
			{"property":"Name","onlyVisualChanges":false,"baseValue":"Customer","mineValue":"Client"}]},
		{"onlyVisualChanges":false,"change":"Deleted","changeDescription":"Attribute 'Sales.Customer.Fax'","changeDetails":[]}]}`)
	h.setDiff(mx.UnitDifference{Type: domainModelType, ID: "dm", Change: "Modified", Raw: raw})
	names := map[string]mx.ResolvedUnit{"dm": {ID: "dm", QualifiedName: "Sales.domainModel", Module: "Sales"}}
	h.setNames(names, names)
	resp := decodeExtract(t, h.postDefault())

	if len(resp.ChangeUnits) != 1 {
		t.Fatalf("want one unit for the renamed entity, got %+v", resp.ChangeUnits)
	}
	u := resp.ChangeUnits[0]
	if u.QualifiedName != "Sales.Client" || u.PreviousQualifiedName != "Sales.Customer" {
		t.Errorf("unit = %s (was %s)", u.QualifiedName, u.PreviousQualifiedName)
	}
	if !strings.Contains(string(u.StructuralDelta), "Sales.Customer.Fax") {
		t.Error("the attribute change belongs to the renamed entity")
	}
}
