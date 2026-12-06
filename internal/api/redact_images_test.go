// internal/api/redact_images_test.go
package api

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"mera-extractor/internal/mx"
	"mera-extractor/internal/mxcli"
)

// ---- password masking ---------------------------------------------------------

// Real values from the 2026-12-06 probe (diff-probe-passwords.json changes the
// admin password and a demo user's password; diff-probe-edits.json adds a
// demo user). All throwaway test values.
var probeSecrets = []string{"N3w-Admin-Passw0rd-XYZ", "DemoPassword1234!", "ChangedPassword5678!"}

func TestMaskSecrets_RealDiffs(t *testing.T) {
	for _, fixture := range []string{"testdata/diff-probe-passwords.json", "testdata/diff-probe-edits.json"} {
		for _, ud := range loadRealDiff(t, fixture) {
			masked := string(maskSecrets(ud.Raw))
			for _, secret := range probeSecrets {
				if strings.Contains(masked, secret) {
					t.Errorf("%s %s: %q survived masking", fixture, ud.Type, secret)
				}
			}
			if strings.Contains(string(ud.Raw), "Password") && !strings.Contains(masked, `"***"`) {
				t.Errorf("%s %s: the password entries must stay, masked", fixture, ud.Type)
			}
		}
	}
}

func TestMaskSecrets_KeepsTheEntryAndEmptyValues(t *testing.T) {
	raw := json.RawMessage(`{"changeDetails":[{"change":"Added","changeDescription":"Demo user 'd'","changeDetails":[
		{"property":"Password","baseValue":"","mineValue":"s3cret"},
		{"property":"User name","baseValue":"","mineValue":"d"},
		{"property":"Count","baseValue":1.50,"mineValue":2}]}]}`)
	got := maskSecrets(raw)
	if strings.Contains(string(got), "s3cret") {
		t.Fatal("secret survived")
	}
	var unit struct {
		ChangeDetails []struct {
			ChangeDetails []struct {
				Property  string          `json:"property"`
				BaseValue json.RawMessage `json:"baseValue"`
				MineValue json.RawMessage `json:"mineValue"`
			} `json:"changeDetails"`
		} `json:"changeDetails"`
	}
	if err := json.Unmarshal(got, &unit); err != nil {
		t.Fatal(err)
	}
	want := map[string][2]string{
		"Password":  {`""`, `"***"`}, // the entry stays; empty stays empty
		"User name": {`""`, `"d"`},   // not a password: untouched
		"Count":     {`1.50`, `2`},   // numbers kept exactly as written
	}
	props := unit.ChangeDetails[0].ChangeDetails
	if len(props) != len(want) {
		t.Fatalf("entries = %d, want %d", len(props), len(want))
	}
	for _, p := range props {
		w := want[p.Property]
		if string(p.BaseValue) != w[0] || string(p.MineValue) != w[1] {
			t.Errorf("%s: %s -> %s, want %s -> %s", p.Property, p.BaseValue, p.MineValue, w[0], w[1])
		}
	}
}

func TestMaskSecrets_NothingToMaskIsByteIdentical(t *testing.T) {
	for _, ud := range loadRealDiff(t, "testdata/diff-probe-domainmodel-edits.json") {
		if got := maskSecrets(ud.Raw); string(got) != string(ud.Raw) {
			t.Errorf("%s was rewritten although it holds no password", ud.Type)
		}
	}
}

func TestMaskSecrets_UnparseableIsDroppedNotPassedThrough(t *testing.T) {
	if got := maskSecrets(json.RawMessage(`{"property":"Password","mineValue":"x"`)); got != nil {
		t.Errorf("want nil for unparseable input that mentions a password, got %s", got)
	}
}

// End to end: no secret may appear anywhere in the response body.
func TestExtract_NoPasswordReachesTheResponse(t *testing.T) {
	h := newHarness(t)
	diffs := loadRealDiff(t, "testdata/diff-probe-passwords.json")
	h.setDiff(diffs...)
	h.setNames(map[string]mx.ResolvedUnit{}, map[string]mx.ResolvedUnit{})
	w := h.postDefault()
	resp := decodeExtract(t, w)
	for _, secret := range append(probeSecrets, `"1"`) {
		if strings.Contains(w.Body.String(), secret) {
			t.Errorf("%s reached the response body", secret)
		}
	}
	units := unitsByName(resp)
	demo := wantUnit(t, units, "demo_probe", "Security$DemoUser", "Modified")
	if !strings.Contains(string(demo.StructuralDelta), `"***"`) {
		t.Errorf("the demo user's password change should show, masked: %s", demo.StructuralDelta)
	}
	app := wantUnit(t, units, "AppSecurity", projectSecurityType, "Modified")
	if !strings.Contains(string(app.StructuralDelta), "Admin password") {
		t.Errorf("the admin password change should show, masked: %s", app.StructuralDelta)
	}
}

// ---- image collections -------------------------------------------------------------

// Real `mxcli describe imagecollection` lines (v0.35.0, 2026-12-06, Team Server
// test app), trimmed to four images. POST_2's data is TRUNCATED real JPEG
// data: the full line is 164 KB.
func realImageMDL(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/imagecollection-real-trim.mdl")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSummarizeImageCollection_KeepsOnlyChangedImagesWithoutData(t *testing.T) {
	in := realImageMDL(t)
	got := summarizeImageCollection(in, map[string]bool{"POST_2": true, "nanoflow": true}, false)

	if len(got) > 600 {
		t.Errorf("summary is %d bytes; it should be a few lines:\n%s", len(got), got)
	}
	for _, want := range []string{
		"create or modify image collection ApplicationAdministration.Images {",
		`image "nanoflow" ( Data: <png, 1,8`, // quoted name matched unquoted
		"image POST_2 ( Data: <jpeg, ",
		"data omitted>",
		"-- 2 unchanged image(s) omitted",
		"};",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("summary lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "image _1") || strings.Contains(got, `"workflow"`) {
		t.Errorf("unchanged images must be left out:\n%s", got)
	}
	if strings.Index(got, "omitted\n};") < 0 {
		t.Errorf("the omitted note belongs inside the collection, before its closing brace:\n%s", got)
	}
}

func TestSummarizeImageCollection_WholeCollectionKeepsEveryImage(t *testing.T) {
	got := summarizeImageCollection(realImageMDL(t), nil, true)
	if n := strings.Count(got, "data omitted>"); n != 4 {
		t.Errorf("an added or deleted collection lists all 4 images, got %d:\n%s", n, got)
	}
	if strings.Contains(got, "unchanged image") {
		t.Error("nothing is unchanged in a whole-collection change")
	}
}

// If mxcli ever changes the line format, the image filter stops matching. The
// bytes must still never get through.
func TestSummarizeImageCollection_UnknownShapeStillLosesTheBytes(t *testing.T) {
	data := strings.Repeat("iVBORw0KGgoAAAANSUhEUgAA", 40)
	in := "mdl 1;\ncreate or modify image collection M.Images {\n  picture X with bytes '" + data + "';\n};"
	got := summarizeImageCollection(in, nil, false)
	if strings.Contains(got, data) {
		t.Error("base64 survived the safety net")
	}
	if !strings.Contains(got, "<png, ") {
		t.Errorf("got %s", got)
	}
}

func TestDescribeImageData(t *testing.T) {
	// "iVBORw0KGgo" = \x89PNG\r\n\x1a\n; 8 base64 chars with one "=" decode to 5 bytes.
	cases := map[string]string{
		"iVBORw0KGgoAAAANSUhEUgAAAAEAAAAB": "<png, 24 bytes, data omitted>",
		"/9j/4AAQSkZJRgABAQAAAQABAAD/2wCE": "<jpeg, 24 bytes, data omitted>",
		"R0lGODlhAQABAIAAAP///wAAACH5BAEA": "<gif, 24 bytes, data omitted>",
		"PHN2ZyB4bWxucz0iaHR0cDovL3d3dy53": "<svg, 24 bytes, data omitted>",
		"AAAAAAAA":                         "<image, 6 bytes, data omitted>",
		"QUJDRA==":                         "<image, 4 bytes, data omitted>",
	}
	for in, want := range cases {
		if got := describeImageData(in); got != want {
			t.Errorf("describeImageData(%q) = %q, want %q", in, got, want)
		}
	}
	if got := groupThousands(163935); got != "163,935" {
		t.Errorf("groupThousands = %q", got)
	}
}

func TestChangedImages_RealDeltaAndRename(t *testing.T) {
	// The real structuralDelta of the Team Server pair's image collection.
	real := []byte(`{"type":"Images$ImageCollection","change":"Modified","changeDetails":[
		{"onlyVisualChanges":false,"change":"Added","changeDescription":"Image 'POST_2'","changeDetails":[
			{"property":"Image","onlyVisualChanges":false,"baseValue":"","mineValue":"System.Byte[]"},
			{"property":"Image format","onlyVisualChanges":false,"baseValue":"","mineValue":"Jpg"},
			{"property":"Name","onlyVisualChanges":false,"baseValue":"","mineValue":"POST_2"}]}]}`)
	base, head := changedImages(real)
	if !head["POST_2"] || len(head) != 1 {
		t.Errorf("head = %v", head)
	}
	_ = base

	renamed := []byte(`{"changeDetails":[{"change":"Modified","changeDescription":"Image 'logo_new'","changeDetails":[
		{"property":"Name","baseValue":"logo","mineValue":"logo_new"}]}]}`)
	base, head = changedImages(renamed)
	if !base["logo"] || base["logo_new"] || !head["logo_new"] {
		t.Errorf("a renamed image is found by its old name on base: base=%v head=%v", base, head)
	}
}

// Through the handler: the describe output is summarized on both sides.
func TestExtract_ImageCollectionShipsMetadataOnly(t *testing.T) {
	h := newHarness(t)
	raw := json.RawMessage(`{"type":"Images$ImageCollection","id":"ic","change":"Modified","changeDetails":[
		{"onlyVisualChanges":false,"change":"Added","changeDescription":"Image 'POST_2'","changeDetails":[]}]}`)
	h.setDiff(mx.UnitDifference{Type: "Images$ImageCollection", ID: "ic", Change: "Modified", Raw: raw})
	names := map[string]mx.ResolvedUnit{"ic": {ID: "ic", QualifiedName: "ApplicationAdministration.Images", Module: "ApplicationAdministration"}}
	h.setNames(names, names)
	full := realImageMDL(t)
	h.srv.Deps.Describe = func(ctx context.Context, req mxcli.DescribeRequest) (string, error) {
		if req.MprPath == h.baseMpr { // POST_2 is new: not on base
			return strings.Replace(full, full[strings.Index(full, "  image POST_2"):strings.LastIndex(full, "};")], "", 1), nil
		}
		return full, nil
	}
	resp := decodeExtract(t, h.postDefault())
	u := resp.ChangeUnits[0]

	if !strings.Contains(u.AfterMdl, "image POST_2 ( Data: <jpeg") || strings.Contains(u.AfterMdl, "/9j/") {
		t.Errorf("after: %s", u.AfterMdl)
	}
	if strings.Contains(u.BeforeMdl, "Data: '") || !strings.Contains(u.BeforeMdl, "3 unchanged image(s) omitted") {
		t.Errorf("before: %s", u.BeforeMdl)
	}
	if u.TokenEstimate > 300 {
		t.Errorf("token estimate %d should reflect the summary, not the bytes", u.TokenEstimate)
	}
}
