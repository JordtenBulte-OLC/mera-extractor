package mxcli

import (
	"reflect"
	"testing"
)

// Real `mxcli show entities Other --json` output (v0.35.0, 2026-12-06),
// banner stripped. Entities carry only "Entity", no Module/Name/Qualified Name.
const realEntitiesJSON = `[
  {"AccessRules": 0, "Assocs": 1, "Attrs": 1, "Entity": "Other.Part", "Events": 0,
   "Indexes": 0, "Type": "Persistent", "Validations": 0},
  {"AccessRules": 0, "Assocs": 1, "Attrs": 1, "Entity": "Other.Thing", "Events": 0,
   "Indexes": 0, "Type": "Persistent", "Validations": 0}
]`

// Real `mxcli show associations Other --json` output, same run.
const realAssociationsJSON = `[
  {"Child": "Other.Part", "Module": "Other", "Name": "Thing_Part", "Owner": "Default",
   "Parent": "Other.Thing", "Qualified Name": "Other.Thing_Part", "Storage": "Column",
   "Type": "Reference"}
]`

func TestParseUnitList_EntitiesGetTheCommonFields(t *testing.T) {
	got, err := parseUnitList(realEntitiesJSON)
	if err != nil {
		t.Fatal(err)
	}
	want := []UnitSummary{
		{Module: "Other", Name: "Part", QualifiedName: "Other.Part", Entity: "Other.Part"},
		{Module: "Other", Name: "Thing", QualifiedName: "Other.Thing", Entity: "Other.Thing"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

func TestParseUnitList_OtherTypesAreUntouched(t *testing.T) {
	got, err := parseUnitList(realAssociationsJSON)
	if err != nil {
		t.Fatal(err)
	}
	want := []UnitSummary{{Module: "Other", Name: "Thing_Part", QualifiedName: "Other.Thing_Part"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestParseUnitList_RejectsNonJSON(t *testing.T) {
	if _, err := parseUnitList("Error: no project"); err == nil {
		t.Error("want an error for non-JSON output")
	}
}

func TestParseNavigationProfiles(t *testing.T) {
	// Real output (v0.35.0, 2026-12-06), banner stripped.
	const real = `[
  {"HomePage": "MyFirstModule.Home_Web", "Kind": "Responsive", "LoginPage": "-",
   "MenuItems": 2, "Profile": "Responsive", "RoleHomes": 0}
]`
	got, err := parseNavigationProfiles(real)
	if err != nil || !reflect.DeepEqual(got, []string{"Responsive"}) {
		t.Errorf("got %v, %v; want [Responsive]", got, err)
	}
	if _, err := parseNavigationProfiles("(no project)"); err == nil {
		t.Error("want an error for non-JSON output")
	}
}
