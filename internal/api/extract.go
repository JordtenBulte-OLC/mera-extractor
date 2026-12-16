// internal/api/extract.go
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"mera-extractor/internal/gitops"
	"mera-extractor/internal/mx"
	"mera-extractor/internal/mxcli"
)

// ---------------------------------------------------------------------------
// Request
// ---------------------------------------------------------------------------

type unitRequest struct {
	UnitType      string `json:"unitType"`
	QualifiedName string `json:"qualifiedName"`
}

type extractRequest struct {
	RequestID string `json:"requestId"` // echoed back; idempotency is not implemented yet
	RepoURL   string `json:"repoUrl"`
	Username  string `json:"username"`
	Pat       string `json:"pat"`
	BaseSha   string `json:"baseSha"`
	HeadSha   string `json:"headSha"`

	// Escape hatch. When either is set, the diff path is skipped entirely and
	// the old naive enumeration runs against the HEAD worktree, returning the
	// pre-Stage-8 response shape unchanged. Units takes precedence over Modules.
	Units   []unitRequest `json:"units"`
	Modules []string      `json:"modules"`
}

// ---------------------------------------------------------------------------
// Response — manual §1.4's frozen shape, minus referenceGraph (a later phase)
// ---------------------------------------------------------------------------

type changeUnit struct {
	Module        string `json:"module"`
	UnitType      string `json:"unitType"`      // the mx diff type, e.g. "Microflows$Microflow"
	QualifiedName string `json:"qualifiedName"` // head-side name, falling back to base-side

	// PreviousQualifiedName is set only when the base and head sides resolved
	// to different names — i.e. the unit was renamed in this commit. Not in
	// manual §1.4; additive and omitempty, so no existing consumer sees a change.
	PreviousQualifiedName string `json:"previousQualifiedName,omitempty"`

	// QualifiedNameSynthesized marks a name inferred from the containment
	// chain rather than read from a real $QualifiedName — see mx.ResolvedUnit.
	QualifiedNameSynthesized bool `json:"qualifiedNameSynthesized,omitempty"`

	ChangeKind      string          `json:"changeKind"` // Added | Modified | Deleted
	StructuralDelta json.RawMessage `json:"structuralDelta,omitempty"`
	BeforeMdl       string          `json:"beforeMdl,omitempty"`
	AfterMdl        string          `json:"afterMdl,omitempty"`
	TokenEstimate   int             `json:"tokenEstimate"`
}

type extractResponse struct {
	RequestID string `json:"requestId,omitempty"`

	// MendixVersion is a fact about the SUBJECT: the Studio Pro version the
	// head commit's .mpr was last edited with (from `mx show-version`). A
	// consumer uses it to caption the diff and decide which metamodel rules
	// apply.
	MendixVersion string `json:"mendixVersion,omitempty"`

	// StorageFormat is the head .mpr's storage format, "MPRv1" or "MPRv2"
	// (manual §1.4), read with `mxcli show version` — see mxcli.StorageFormat.
	// Omitted, with a warning, when it could not be read.
	StorageFormat string `json:"storageFormat,omitempty"`

	// MxcliVersion and MxToolsetVersion are PROVENANCE, not facts about the
	// app: which tool builds generated this payload.
	//
	// MxcliVersion — the `mxcli` build that rendered beforeMdl / afterMdl.
	//
	// MxToolsetVersion — the `mx` toolset build ("Mx Toolset vX.Y.Z") that
	// ran the diff. Populated ONLY when it differs from MendixVersion: with
	// MxResolve's exact-match rule (manual §1.3, no substitution) the two are
	// normally the same string, and echoing it back then is just noise next
	// to mendixVersion. A value present here means the diff was produced by a
	// toolset build that does not match the app — worth flagging.
	MxcliVersion     string `json:"mxcliVersion,omitempty"`
	MxToolsetVersion string `json:"mxToolsetVersion,omitempty"`

	ChangeUnits []changeUnit      `json:"changeUnits"`
	TextDiffs   []gitops.TextDiff `json:"textDiffs,omitempty"`
	Warnings    []string          `json:"warnings,omitempty"`
}

// mxToolsetVersionForResponse returns the mx toolset version to put in the
// response, which is nothing at all when it matches the app's own Mendix
// version. See extractResponse.MxToolsetVersion for why.
func mxToolsetVersionForResponse(mendixVersion, toolsetVersion string) string {
	if toolsetVersion == mendixVersion {
		return ""
	}
	return toolsetVersion
}

// legacyExtractResponse is the pre-Stage-8 shape, kept byte-identical for the
// Units/Modules escape hatch. Deliberately a separate type rather than shared
// omitempty fields on extractResponse — that way "the old response is
// unchanged" is guaranteed by the type system instead of by careful tagging.
type legacyExtractResponse struct {
	MprPath  string       `json:"mprPath"`
	Units    []unitResult `json:"units"`
	Warnings []string     `json:"warnings,omitempty"`
}

type unitResult struct {
	QualifiedName string `json:"qualifiedName"`
	Mdl           string `json:"mdl,omitempty"`
	Warning       string `json:"warning,omitempty"`
}

// ---------------------------------------------------------------------------
// diff type → mxcli unit type
// ---------------------------------------------------------------------------

// diffTypeToMxcli maps the type strings `mx diff` puts in each
// unitDifference's `type` onto the unit types `mxcli describe` accepts.
//
// mx diff speaks the STORAGE vocabulary, the one `mx analyze-mpr` also uses:
// pages arrive as Forms$Page, not as the Pages$Page that `mx dump-mpr` uses
// (settled 2026-10-22, see the design notes §6). Most namespaces are spelled
// the same in both; where they differ, mx.dumpMprUnitTypes translates for
// dump-mpr and this table keeps only the spelling mx diff actually emits.
//
// Every key below is CONFIRMED by real output, in three parts: mx diff
// reported the type string, dump-mpr resolved the unit's id to a qualified
// name, and `mxcli describe <type> <name>` rendered MDL for it. Unless noted,
// the evidence is a probe on 2026-12-06 (mx 11.13.0, mxcli v0.29.0): two
// throwaway projects from `mx create-project`, one element of each kind added
// with mxcli, then diffed. Types the probe could not create are confirmed from
// the MERA app instead (analyze-mpr inventory plus a describe of a real unit).
//
// Correction, logged 2026-12-06: this table used to carry nested types
// (DomainModels$Entity, DomainModels$Association,
// DomainModels$CrossAssociation, Security$ModuleRole) on the theory that a
// domain model edit might surface at that granularity. It does not. Adding an
// entity and an attribute arrived as one Modified DomainModels$DomainModel,
// and a new module role as Security$ModuleSecurity. Those keys could never
// match, so they are gone. See knownNotDescribable for what that means for
// domain model changes.
//
// Completeness is not required for correctness. A type in neither table
// produces exactly one warning naming the string mx emitted, so a real run
// says precisely which key to add.
var diffTypeToMxcli = map[string]string{
	// Documents seen in real diffs of the MERA app before the probe.
	"Microflows$Microflow":   "microflow",
	"Images$ImageCollection": "imagecollection",
	"Forms$Page":             "page",

	// Probe: added, diffed, named and described.
	"Microflows$Nanoflow":                  "nanoflow",
	"Forms$Snippet":                        "snippet",
	"Forms$Layout":                         "layout",
	"Constants$Constant":                   "constant",
	"Enumerations$Enumeration":             "enumeration",
	"JsonStructures$JsonStructure":         "jsonstructure",
	"JavaActions$JavaAction":               "javaaction",
	"Workflows$Workflow":                   "workflow",
	"Queues$Queue":                         "taskqueue", // "queue" is the deprecated alias
	"ScheduledEvents$ScheduledEvent":       "scheduledevent",
	"RegularExpressions$RegularExpression": "regularexpression",
	"Menus$MenuDocument":                   "menu",
	"Rest$PublishedRestService":            "publishedrestservice",
	"Rest$ConsumedRestService":             "consumedrestservice",
	"Rest$ConsumedODataService":            "consumedodataservice",
	"DatabaseConnector$DatabaseConnection": "databaseconnection",
	"DataTransformers$DataTransformer":     "datatransformer",

	// Correction, logged 2026-12-06: this was in knownNotDescribable as "mxcli
	// has no javascriptaction type". That was true of v0.19.0. The current
	// mxcli has one, and the probe confirmed it end to end.
	"JavaScriptActions$JavaScriptAction": "javascriptaction",

	// In the MERA app's analyze-mpr inventory (so this is the spelling mx diff
	// uses), and a describe of a real unit rendered MDL. Not yet seen in a diff.
	"Forms$BuildingBlock":          "buildingblock",
	"ImportMappings$ImportMapping": "importmapping",
	"ExportMappings$ExportMapping": "exportmapping",

	// Not mapped because there is no real type string yet: rule,
	// businesseventservice, publishedodataservice and consumedmcpservice could
	// not be created in the probe. The warning mechanism will name them when a
	// real commit contains one.
	//
	// CustomBlobDocuments$CustomBlobDocument is not here on purpose: one
	// storage type covers several mxcli types. See customDocumentTypeToMxcli.
}

// customBlobDocumentType is the single storage type behind several mxcli
// describe types. The probe added an AI model, an agent and a knowledge base,
// and mx diff reported all three as this.
const customBlobDocumentType = "CustomBlobDocuments$CustomBlobDocument"

// customDocumentTypeToMxcli tells a custom blob document's real kind from its
// dump-mpr `customDocumentType` field (mx.ResolvedUnit.CustomDocumentType).
// All three were confirmed by the probe (diff, dump-mpr and describe).
//
// A consumed MCP service is probably a custom blob document too, but its
// customDocumentType has not been seen yet. An unknown value warns once and
// the unit ships without MDL, the same as an unrecognised diff type.
var customDocumentTypeToMxcli = map[string]string{
	"agenteditor.model":         "aimodel",
	"agenteditor.agent":         "agent",
	"agenteditor.knowledgebase": "knowledgebase",
}

// knownNotDescribable lists diff types that legitimately produce no MDL,
// with the reason. Separating these from genuinely unknown types is what keeps
// the warning list actionable: a warning should mean "confirm this and extend
// the map", not "this is working as designed". Each unit still ships with its
// structuralDelta, which carries mx diff's own description of the change.
var knownNotDescribable = map[string]string{
	// mxcli's `module` renders the module's ENTIRE contents. Calling it here
	// would reintroduce exactly the full-app enumeration Stage 8 exists to
	// eliminate. Correction, logged 2026-12-06: this key used to be
	// Projects$Module, the dump-mpr spelling. mx diff reported a new module as
	// Projects$ModuleImpl, so the old key never matched.
	"Projects$ModuleImpl": "mxcli `module` would render the whole module's contents",

	"Projects$Folder": "folders have no mxcli describe type",

	// Confirmed present in a real app via analyze-mpr's unit-type inventory.
	"Projects$ProjectConversion":       "a record of a past Studio Pro upgrade; nothing to review",
	"Forms$PageTemplate":               "no mxcli describe type",
	"CustomIcons$CustomIconCollection": "no mxcli describe type",
	"Texts$SystemTextCollection":       "no mxcli describe type",
	"Projects$ModuleSettings":          "mxcli `settings` is project-level, not module-level",

	// Module roles arrive inside this unit, not as Security$ModuleRole units.
	"Security$ModuleSecurity": "no mxcli describe type; structuralDelta names the changed module roles",

	// DomainModels$DomainModel, Security$ProjectSecurity,
	// Settings$ProjectSettings and Navigation$NavigationDocument used to be
	// listed here. They are split into reviewable units instead: see
	// expandedTypes in expand.go.
}

// ---------------------------------------------------------------------------
// Handler
// ---------------------------------------------------------------------------

// respondExtractError wraps respondError with the one piece of context that
// only /extract's handlers have: requestId, the correlation ID the caller
// itself minted (manual §1.4). It rides inside err's text, so it lands in
// respondError's unconditional server-side log line automatically, and in
// the client-visible message too for anything under 5xx — that's fine,
// requestId isn't sensitive, and the caller already knows its own value.
func respondExtractError(w http.ResponseWriter, r *http.Request, req extractRequest, status int, err error) {
	respondError(w, r, status, fmt.Errorf("requestId=%s: %w", req.RequestID, err))
}

// annotateExtractRequest tags the access log with who asked for what. It also
// logs one line straight away: /extract can run for minutes, and the "←" line
// only appears at the end, so without this a hung extraction would show an
// rid and a route but not which repo or commits it was stuck on.
func annotateExtractRequest(r *http.Request, req extractRequest) {
	kv := []any{"requestId", req.RequestID, "repo", redactURL(req.RepoURL),
		"user", req.Username, "base", shortSha(req.BaseSha), "head", shortSha(req.HeadSha)}
	if len(req.Units) > 0 || len(req.Modules) > 0 {
		kv = append(kv, "reqUnits", len(req.Units), "reqModules", len(req.Modules))
	}
	annotate(r, kv...)
	log.Printf("http rid=%s extract started requestId=%s repo=%s base=%s head=%s",
		requestRID(r), logValue(req.RequestID), logValue(redactURL(req.RepoURL)),
		logValue(shortSha(req.BaseSha)), logValue(shortSha(req.HeadSha)))
}

// logWarnings writes one line per response warning. The access log only
// carries the count, and the caller may not keep the response body — which is
// how a week of nameless extractions went unexplained (2026-10-22): the cause
// was in the warnings all along, and nobody stored them.
func logWarnings(r *http.Request, req extractRequest, warnings []string) {
	for _, w := range warnings {
		log.Printf("http rid=%s extract warning requestId=%s: %s",
			requestRID(r), logValue(req.RequestID), strings.TrimSpace(w))
	}
}

// logIfNothingNamed is the loud half of a quiet degrade. A unit without a name
// still ships (type, changeKind, structuralDelta), but when NO unit has one the
// review payload is close to useless, and that must not hide among warnings.
// The resolve warnings carry mx's own stderr, so the line says why.
func logIfNothingNamed(r *http.Request, req extractRequest, plans []changePlan, resolveWarnings []string) {
	if len(plans) == 0 {
		return
	}
	for _, p := range plans {
		if p.unit.QualifiedName != "" {
			return
		}
	}
	cause := "dump-mpr succeeded but none of the diff's unit ids were in its output"
	if len(resolveWarnings) > 0 {
		cause = strings.Join(resolveWarnings, " | ")
	}
	log.Printf("http rid=%s ERROR extract: none of %d change units could be named requestId=%s: %s",
		requestRID(r), len(plans), logValue(req.RequestID), strings.TrimSpace(cause))
}

// changeKindCounts renders e.g. "Added:2,Modified:5" in a stable order.
func changeKindCounts(units []changeUnit) string {
	counts := map[string]int{}
	for _, u := range units {
		counts[u.ChangeKind]++
	}
	kinds := make([]string, 0, len(counts))
	for k := range counts {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	parts := make([]string, 0, len(kinds))
	for _, k := range kinds {
		parts = append(parts, fmt.Sprintf("%s:%d", k, counts[k]))
	}
	if len(parts) == 0 {
		return "0"
	}
	return strings.Join(parts, ",")
}

// cloneForExtract runs Step 1 (both worktrees) and returns a release func
// that the caller must defer. It stops the heartbeat and removes the workdir.
//
// Heartbeat the workspace for as long as this request holds it, so a slow
// extraction is not mistaken for an orphan and reaped mid-flight by the
// janitor. Nil-safe when no workspace manager is wired, which is the case
// in every handler test.
//
// The clone's phases (fetch/base/head/prefetch) are recorded as sub-steps of
// the running "clone" stage, so a clone timeout says which phase ate the time.
//
// checkHead, if non-nil, runs on head's lone .mpr before the slow model
// checkouts (gitops.CloneBothRequest.CheckHead).
func (s *Server) cloneForExtract(ctx context.Context, d Deps, req extractRequest, stages *stageTimer, checkHead func(context.Context, string) error) (gitops.CloneBothResult, func(), error) {
	clone, err := d.CloneBoth(ctx, s.WorkRoot, gitops.CloneBothRequest{
		RepoURL:   req.RepoURL,
		Username:  req.Username,
		Pat:       req.Pat,
		BaseSha:   req.BaseSha,
		HeadSha:   req.HeadSha,
		OnStep:    stages.sub,
		CheckHead: checkHead,
	})
	if err != nil {
		return clone, nil, err
	}
	stopHeartbeat := s.Workspace.Track(clone.WorkDir)
	// Same reasoning as before Stage 8: the whole lifecycle fits in one
	// request, so cleaning up on the way out is correct and keeps the
	// container's disk from filling up over many requests. The heartbeat
	// stops first, so it never writes into a dir being removed.
	release := func() {
		stopHeartbeat()
		d.Cleanup(clone.WorkDir)
	}
	return clone, release, nil
}

// cloneFailure gives a clone that ran out of MERA_CLONE_TIMEOUT its code;
// any other clone error passes through unchanged.
func cloneFailure(err error) error {
	if errors.Is(err, gitops.ErrCloneTimeout) {
		return &extractFailure{
			Code: codeCloneTimeout,
			Message: "cloning the repository did not finish in time; the app may be too large " +
				"for the current clone timeout (MERA_CLONE_TIMEOUT) or Team Server is slow",
			cause: err,
		}
	}
	return err
}

// extractDiff is the Stage 8 default path: real change detection via mx diff.
// It returns its outcome rather than writing it: the run outlives the request
// that started it, and every job sharing the run reads its own copy (jobs.go).
func (s *Server) extractDiff(ctx context.Context, r *http.Request, d Deps, req extractRequest, stages *stageTimer) extractOutcome {
	defer stages.stop()
	fail := func(status int, err error) extractOutcome {
		return extractOutcome{status: status, err: err}
	}

	// A bootstrap binary, used only to read each side's Mendix version.
	// show-version is confirmed version-agnostic (10.24.26 and 11.13.0 read
	// the same .mpr identically, 2026-12-16), which is what breaks the "need
	// the version to pick a binary, need a binary to read the version" cycle.
	// A failure here is a server misconfiguration (no binaries installed
	// under MxRoot), not a bad request. Picked BEFORE the clone, so the
	// version check can run on head's .mpr before the slow checkouts.
	boot, err := d.MxHighest(s.MxRoot)
	if err != nil {
		return fail(http.StatusInternalServerError,
			fmt.Errorf("no usable mx binary under %s: %w", describeMxRoot(s.MxRoot), err))
	}
	// Leases keep DELETE /admin/versions/{v} from removing a version this
	// run is executing (leases.go). Held until the run ends.
	releaseBoot, err := s.mxLeases.acquire(boot.Version)
	defer releaseBoot()
	if err != nil {
		return fail(http.StatusServiceUnavailable, err)
	}

	// checkHead is the early version check: it runs on head's lone .mpr,
	// after the fetch and before either model checkout. It only refuses a
	// version that is definitely not installed; anything it cannot tell is
	// left to the full prepare below (degrade, don't fail).
	checkHead := func(ctx context.Context, dir string) error {
		_, info, err := d.PrepareMpr(ctx, boot, dir)
		if err != nil {
			log.Printf("http rid=%s early version check skipped: %v", requestRID(r), err)
			return nil
		}
		if _, err := d.MxResolve(s.MxRoot, info.MendixVersion); err != nil {
			return s.unsupportedVersion(d, info.MendixVersion, err)
		}
		return nil
	}

	stages.start("clone")
	clone, release, err := s.cloneForExtract(ctx, d, req, stages, checkHead)
	if err != nil {
		var f *extractFailure
		if errors.As(err, &f) && f.Code == codeUnsupportedMendixVersion {
			return fail(http.StatusUnprocessableEntity, err)
		}
		// A malformed (as opposed to missing) SHA also lands here as a 502,
		// because gitops validates internally and exports no predicate to ask
		// first. Worth revisiting if it turns out to confuse callers.
		return fail(http.StatusBadGateway, cloneFailure(err))
	}
	defer release()

	var warnings []string

	stages.start("prepare")
	headMpr, headInfo, err := d.PrepareMpr(ctx, boot, clone.HeadDir)
	if err != nil {
		return fail(http.StatusInternalServerError, fmt.Errorf("prepare head .mpr: %w", err))
	}
	baseMpr, baseInfo, err := d.PrepareMpr(ctx, boot, clone.BaseDir)
	if err != nil {
		return fail(http.StatusInternalServerError, fmt.Errorf("prepare base .mpr: %w", err))
	}

	// A Projects$ProjectConversion unit is NOT a reason to refuse the commit.
	// It persists in the model after a Studio Pro upgrade completes — a healthy
	// app that has ever been upgraded carries one forever, and diffs fine. This
	// was a 422 gate until a real run rejected every commit of the test app;
	// see mx.ErrUnsupportedVersionMigrationCommit for the full story. The
	// authoritative signal is mx actually failing to parse, handled at Diff below.
	//
	// NOTE: currently inert — PrepareMpr reads the version via `mx show-version`
	// now (analyze-mpr crashes on some models), and show-version does not report
	// the unit inventory, so HasProjectConversion is always false here. The Diff
	// failure path below is unaffected and remains the real signal. Kept wired so
	// it lights up again if analyze-mpr is ever restored to PrepareMpr.
	if headInfo.HasProjectConversion || baseInfo.HasProjectConversion {
		warnings = append(warnings, "a Projects$ProjectConversion unit is present "+
			"(a record of a past Studio Pro upgrade); proceeding")
	}

	// The head is what's under review, so its version selects the binary.
	// A mismatch is legal — a version bump that is not itself a migration
	// commit — but the reviewer should know the two sides disagree.
	if baseInfo.MendixVersion != headInfo.MendixVersion {
		warnings = append(warnings, fmt.Sprintf(
			"base is Mendix %s but head is %s; using the head binary for both",
			baseInfo.MendixVersion, headInfo.MendixVersion))
	}

	// Lease first, then resolve: a version removed in between is then either
	// refused here or already gone from MxResolve, never half-used. One lease
	// per version per run, so inUse counts runs.
	//
	// A lease refused because the version was removed (errVersionRemoved) is
	// the same outcome as never installed: retrying will not bring it back.
	// Correction, logged 2026-12-16: that path answered 503 "…; retry", which
	// read as "extractor busy" to a caller and was wrong advice.
	if headInfo.MendixVersion != boot.Version {
		releaseBin, err := s.mxLeases.acquire(headInfo.MendixVersion)
		defer releaseBin()
		if err != nil {
			return fail(http.StatusUnprocessableEntity, s.unsupportedVersion(d, headInfo.MendixVersion, err))
		}
	}
	bin, err := d.MxResolve(s.MxRoot, headInfo.MendixVersion)
	if err != nil {
		// manual §1.3: fail loudly, never substitute a nearby version.
		return fail(http.StatusUnprocessableEntity, s.unsupportedVersion(d, headInfo.MendixVersion, err))
	}

	// Logged here, not only on the success line: when a later stage fails,
	// the versions involved are the first thing the reader needs (a real
	// mx diff exit 129 on 2026-12-16 left them unknown).
	log.Printf("http rid=%s extract versions base=%s head=%s mx=%s",
		requestRID(r), baseInfo.MendixVersion, headInfo.MendixVersion, bin.Version)

	stages.start("diff")
	diff, err := d.Diff(ctx, bin, baseMpr, headMpr, filepath.Join(clone.WorkDir, "diff.json"))
	if err != nil {
		// THIS is where a genuine mid-migration snapshot is caught: mx cannot
		// parse it and says so. Detecting on the failure rather than predicting
		// it from analyze-mpr keeps the clean error message without rejecting
		// commits that would have worked.
		if mig := asVersionMigrationFailure(err, headInfo.MendixVersion); mig != nil {
			return fail(http.StatusUnprocessableEntity, mig)
		}
		return fail(diffErrorStatus(err), err)
	}
	if diff.ConflictsFound {
		// Exit code 2. Per manual, the output is still usable.
		warnings = append(warnings, "mx diff reported conflicts (exit 2); results are still usable")
	}

	stages.start("resolve")
	baseNames, headNames, resolveWarnings := resolveBothSides(ctx, d, bin, baseMpr, headMpr, clone.WorkDir, diff.UnitDifferences)
	warnings = append(warnings, resolveWarnings...)

	plans, planWarnings := planChangeUnits(diff.UnitDifferences, baseNames, headNames)
	warnings = append(warnings, planWarnings...)
	logIfNothingNamed(r, req, plans, resolveWarnings)

	stages.start("describe")
	// Domain models and the project-level documents become one unit per
	// entity, association, user role, demo user or navigation profile.
	plans, expandWarnings := expandContainerUnits(ctx, d, baseMpr, headMpr, plans)
	warnings = append(warnings, expandWarnings...)
	units, describeWarnings := describeChangeUnits(ctx, d, baseMpr, headMpr, plans)
	warnings = append(warnings, describeWarnings...)
	units = filterUnchanged(plans, units)

	// Step 10 — the non-model half of the commit: javasource, theme,
	// deployment and loose .json. Runs against the bare repo, which needs no
	// working tree and no credentials: both worktrees were checked out, so
	// every blob either side is already local despite the blob:none filter.
	// Cleanly separable from the mx path, so a failure here is a warning.
	stages.start("textdiffs")
	textDiffs, err := d.TextDiffs(ctx, clone.RepoDir, req.BaseSha, req.HeadSha, nil)
	if err != nil {
		warnings = append(warnings, "could not compute text diffs: "+err.Error())
	}

	// Provenance. A failure to read either value must not sink an otherwise
	// good extraction: the field is omitted and the warning says why.
	stages.start("version")
	mxcliVer, err := d.MxcliVersion(ctx)
	if err != nil {
		warnings = append(warnings, "could not read mxcli version: "+err.Error())
	}
	// Head only, like mendixVersion: the head is what is under review.
	storageFormat, err := d.MxcliStorageFormat(ctx, headMpr)
	if err != nil {
		warnings = append(warnings, "could not read the .mpr storage format: "+err.Error())
	}

	stages.stop()
	logWarnings(r, req, warnings)
	return extractOutcome{
		fields: []any{"path", "diff", "mendix", headInfo.MendixVersion,
			"unitDiffs", len(diff.UnitDifferences), "changeUnits", changeKindCounts(units),
			"textDiffs", len(textDiffs), "warnings", len(warnings)},
		resp: s.diffResponse(headInfo.MendixVersion, storageFormat, bin.Version, mxcliVer, units, textDiffs, warnings),
	}
}

// diffResponse assembles the 200 body. RequestID is left for each caller to
// set, since callers sharing a run (see inflight.go) each have their own.
func (s *Server) diffResponse(mendixVersion, storageFormat, toolsetVersion, mxcliVer string, units []changeUnit, textDiffs []gitops.TextDiff, warnings []string) extractResponse {
	return extractResponse{
		MendixVersion:    mendixVersion,
		StorageFormat:    storageFormat,
		MxcliVersion:     mxcliVer,
		MxToolsetVersion: mxToolsetVersionForResponse(mendixVersion, toolsetVersion),
		ChangeUnits:      units,
		TextDiffs:        textDiffs,
		Warnings:         warnings,
	}
}

// extractNaive is the pre-Stage-8 path, reached only via the explicit
// Units/Modules escape hatch. It runs against the HEAD worktree — the request
// no longer carries a single `sha`, and head is the only defensible reading of
// "the app" when two commits are in play.
func (s *Server) extractNaive(ctx context.Context, r *http.Request, d Deps, req extractRequest, stages *stageTimer) extractOutcome {
	defer stages.stop()
	fail := func(err error) extractOutcome {
		return extractOutcome{status: http.StatusBadGateway, err: err, fields: []any{"path", "naive"}}
	}

	stages.start("clone")
	clone, release, err := s.cloneForExtract(ctx, d, req, stages, nil)
	if err != nil {
		return fail(cloneFailure(err))
	}
	defer release()

	mprPath, err := d.FindMpr(clone.HeadDir)
	if err != nil {
		return fail(err)
	}

	units := req.Units
	if len(units) == 0 {
		stages.start("enumerate")
		enumerated, err := enumerate(ctx, d, mprPath, req.Modules)
		if err != nil {
			return fail(err)
		}
		units = enumerated
	}

	stages.start("describe")
	unitResults, warnings := describeAll(ctx, d, mprPath, units)
	stages.stop()
	logWarnings(r, req, warnings)

	return extractOutcome{
		naive: &legacyExtractResponse{
			MprPath:  mprPath,
			Units:    unitResults,
			Warnings: warnings,
		},
		fields: []any{"path", "naive", "units", len(unitResults), "warnings", len(warnings)},
	}
}

// describeMxRoot renders MxRoot for an error message, adding what it actually
// resolves to on disk when the configured value is relative.
//
// MERA_MX_ROOT has now caused three separate incidents — "/.mx-binaries" (an
// absolute path at the filesystem root rather than one in the working
// directory), a root one level too shallow to contain <version>/modeler/mx,
// and "./.mx-binaries" read against a working directory that was not the one
// the author had in mind. All three produce an error naming a path that looks
// correct to the person reading it. Resolving it makes the message
// self-diagnosing: the reader sees where the process actually looked.
//
// Note this resolves against the SERVER's working directory, which is the
// point — that is the thing the reader cannot see and is guessing at.
func describeMxRoot(mxRoot string) string {
	abs, err := filepath.Abs(mxRoot)
	if err != nil || abs == mxRoot {
		return fmt.Sprintf("%q", mxRoot)
	}
	return fmt.Sprintf("%q (resolved to %q)", mxRoot, abs)
}

// asVersionMigrationFailure returns a typed migration error if err carries mx's
// unreadable-snapshot parse exception, or nil if it is some other failure.
//
// Both of mx diff's output-bearing error types are checked: the documented
// exit-129 case and the outside-the-table case, because this project has
// already found this CLI family's exit codes unreliable once. Output is
// stdout and stderr together (since 2026-12-16; it was stderr only, while mx
// writes its exception dumps to stdout), so the signature is found in either.
func asVersionMigrationFailure(err error, mendixVersion string) error {
	var output string
	var failed *mx.ErrDiffFailed
	var unexpected *mx.ErrUnexpectedExitCode
	switch {
	case errors.As(err, &failed):
		output = failed.Output
	case errors.As(err, &unexpected):
		output = unexpected.Output
	}
	if mx.IsVersionMigrationFailure(output) {
		return &mx.ErrUnsupportedVersionMigrationCommit{MendixVersion: mendixVersion}
	}
	return nil
}

// diffErrorStatus maps mx diff's typed errors onto HTTP status codes.
//
// The split that matters: a .mpr this binary cannot parse is the caller's
// problem (they picked the commits), while a generic diff failure or an
// exit code outside the documented table is ours.
func diffErrorStatus(err error) int {
	var unsupported *mx.ErrUnsupportedMendixVersion
	if errors.As(err, &unsupported) {
		return http.StatusUnprocessableEntity
	}
	return http.StatusInternalServerError
}

// ---------------------------------------------------------------------------
// Name resolution
// ---------------------------------------------------------------------------

// resolveBothSides runs dump-mpr once per side — head for everything that
// still exists there, base for everything that existed before. A unit renamed
// within the same commit therefore resolves to its old name in base and its
// new one in head, each valid in its own snapshot.
//
// A whole-call failure degrades to a warning rather than a 502. That follows
// manual §1.4's partial-success rule: units still carry type, changeKind and
// structuralDelta, which is a usable (if diminished) review payload, and
// failing the request would throw away a successful clone and diff.
//
// workDir receives dump-mpr's exports, so they are cleaned up with the request.
func resolveBothSides(ctx context.Context, d Deps, bin mx.Binary, baseMpr, headMpr, workDir string, diffs []mx.UnitDifference) (base, head map[string]mx.ResolvedUnit, warnings []string) {
	types := distinctTypes(diffs)

	wantBase := map[string]bool{}
	wantHead := map[string]bool{}
	for _, ud := range diffs {
		if ud.Change != "Added" {
			wantBase[ud.ID] = true
		}
		if ud.Change != "Deleted" {
			wantHead[ud.ID] = true
		}
	}

	base = map[string]mx.ResolvedUnit{}
	head = map[string]mx.ResolvedUnit{}

	// A non-nil map is kept even alongside an error: ResolveQualifiedNames
	// returns both when it had to skip unit types dump-mpr rejected, and the
	// names it did resolve are still good.
	if len(wantBase) > 0 {
		got, err := d.ResolveQualifiedNames(ctx, bin, baseMpr, workDir, types, wantBase)
		if err != nil {
			warnings = append(warnings, "could not resolve base-side names: "+err.Error())
		}
		if got != nil {
			base = got
		}
	}
	if len(wantHead) > 0 {
		got, err := d.ResolveQualifiedNames(ctx, bin, headMpr, workDir, types, wantHead)
		if err != nil {
			warnings = append(warnings, "could not resolve head-side names: "+err.Error())
		}
		if got != nil {
			head = got
		}
	}
	return base, head, warnings
}

// distinctTypes returns the diff's unit types, sorted so the dump-mpr command
// line is deterministic — which makes failures reproducible and lets a test
// assert on the argument.
func distinctTypes(diffs []mx.UnitDifference) []string {
	seen := map[string]bool{}
	var out []string
	for _, ud := range diffs {
		if ud.Type != "" && !seen[ud.Type] {
			seen[ud.Type] = true
			out = append(out, ud.Type)
		}
	}
	sort.Strings(out)
	return out
}

// ---------------------------------------------------------------------------
// Planning
// ---------------------------------------------------------------------------

// changePlan is the internal shape carrying BOTH sides' names through to the
// describe stage. The response has one qualifiedName; describing a renamed
// unit correctly needs two, so they cannot be collapsed before Step 8 runs.
type changePlan struct {
	unit      changeUnit
	mxcliType string // "" when this diff type has no mxcli equivalent
	baseName  string
	headName  string

	// Set only by expandNavigation (see expand.go): mx diff does not say
	// which navigation profile changed, so every profile is described and
	// filterUnchanged drops those whose MDL is identical on both sides. A
	// group whose units are all dropped reports its fallback instead.
	group           int
	dropIfUnchanged bool
	fallback        *changeUnit
}

func planChangeUnits(diffs []mx.UnitDifference, baseNames, headNames map[string]mx.ResolvedUnit) ([]changePlan, []string) {
	var warnings []string
	unmapped := map[string]bool{} // one warning per distinct type, not per unit

	plans := make([]changePlan, 0, len(diffs))
	for _, ud := range diffs {
		baseUnit, hasBase := baseNames[ud.ID]
		headUnit, hasHead := headNames[ud.ID]

		// Head is the current truth; fall back to base for a deleted unit.
		name, module, synthesized := headUnit.QualifiedName, headUnit.Module, headUnit.QualifiedNameSynthesized
		if !hasHead {
			name, module, synthesized = baseUnit.QualifiedName, baseUnit.Module, baseUnit.QualifiedNameSynthesized
		}

		var previous string
		if hasBase && hasHead && baseUnit.QualifiedName != headUnit.QualifiedName {
			previous = baseUnit.QualifiedName
		}

		if fixed, projectLevel := projectLevelNames[ud.Type]; projectLevel {
			// Never resolvable, and not a failure: see projectLevelNames.
			name, module, synthesized = fixed, "", false
		} else if !hasBase && !hasHead {
			warnings = append(warnings, fmt.Sprintf(
				"could not resolve a qualified name for %s id %s (%s)", ud.Type, ud.ID, ud.Change))
		}

		// Three cases, and the difference between the last two is the whole
		// point: an expected no-MDL type stays silent, an unrecognised one
		// asks to be looked at.
		mxcliType, describable := diffTypeToMxcli[ud.Type]
		switch {
		case ud.Type == customBlobDocumentType:
			// The diff type alone doesn't say which kind of document this
			// is. dump-mpr's customDocumentType does. Head first, base for a
			// deleted unit, the same as the name above.
			customType := headUnit.CustomDocumentType
			if !hasHead {
				customType = baseUnit.CustomDocumentType
			}
			mxcliType = customDocumentTypeToMxcli[customType]
			if mxcliType == "" && (hasBase || hasHead) {
				key := ud.Type + "/" + customType
				if !unmapped[key] {
					unmapped[key] = true
					warnings = append(warnings, fmt.Sprintf(
						"unrecognised custom document type %q — reported without MDL; "+
							"add it to customDocumentTypeToMxcli", customType))
				}
			}
			// Unresolved on both sides: already warned above, and there is
			// no name to describe anyway.
		case !describable && !expandedTypes[ud.Type]:
			if _, expected := knownNotDescribable[ud.Type]; !expected && !unmapped[ud.Type] {
				unmapped[ud.Type] = true
				warnings = append(warnings, fmt.Sprintf(
					"unrecognised change unit type %q — reported without MDL; "+
						"add it to diffTypeToMxcli or knownNotDescribable", ud.Type))
			}
		}

		plans = append(plans, changePlan{
			unit: changeUnit{
				Module:                   module,
				UnitType:                 ud.Type,
				QualifiedName:            name,
				PreviousQualifiedName:    previous,
				QualifiedNameSynthesized: synthesized,
				ChangeKind:               ud.Change,
				StructuralDelta:          maskSecrets(ud.Raw), // see redact.go
			},
			mxcliType: mxcliType,
			baseName:  baseUnit.QualifiedName,
			headName:  headUnit.QualifiedName,
		})
	}
	return plans, warnings
}

// ---------------------------------------------------------------------------
// Step 8 — targeted describe, before and after
// ---------------------------------------------------------------------------

type describeOutcome struct {
	unit     changeUnit
	warnings []string
}

// describeChangeUnits renders each changed unit from the side(s) where it
// exists. One goroutine per unit, each doing up to two Describe calls; both
// block on internal/mxcli's global semaphore, so no limit is applied here —
// see MERA-extractor-design-notes.md §3 for why the cap lives there.
//
// Each goroutine writes only to its own index, so no mutex is needed and
// output order matches input order regardless of completion order.
func describeChangeUnits(ctx context.Context, d Deps, baseMpr, headMpr string, plans []changePlan) ([]changeUnit, []string) {
	units := make([]changeUnit, 0, len(plans))
	if len(plans) == 0 {
		return units, nil
	}

	outcomes := make([]describeOutcome, len(plans))

	var wg sync.WaitGroup
	wg.Add(len(plans))
	for i, p := range plans {
		go func(i int, p changePlan) {
			defer wg.Done()
			outcomes[i] = describeOne(ctx, d, baseMpr, headMpr, p)
		}(i, p)
	}
	wg.Wait()

	var warnings []string
	for _, o := range outcomes {
		units = append(units, o.unit)
		warnings = append(warnings, o.warnings...)
	}
	return units, warnings
}

func describeOne(ctx context.Context, d Deps, baseMpr, headMpr string, p changePlan) describeOutcome {
	out := describeOutcome{unit: p.unit}

	// Nothing to render for a type mxcli doesn't know. Already warned once
	// per distinct type in planChangeUnits — don't repeat it per unit.
	if p.mxcliType == "" {
		out.unit.TokenEstimate = tokenEstimate(string(p.unit.StructuralDelta))
		return out
	}

	// Image collections ship metadata only, never image bytes: images.go.
	var baseImages, headImages map[string]bool
	wholeCollection := p.unit.ChangeKind == "Added" || p.unit.ChangeKind == "Deleted"
	if p.mxcliType == "imagecollection" {
		baseImages, headImages = changedImages(p.unit.StructuralDelta)
	}

	if p.unit.ChangeKind != "Added" && p.baseName != "" {
		mdl, err := d.Describe(ctx, mxcli.DescribeRequest{
			MprPath: baseMpr, UnitType: p.mxcliType, QualifiedName: p.baseName,
		})
		if err != nil {
			// manual §1.4's core rule: one bad unit never fails the batch.
			out.warnings = append(out.warnings, "describe base "+p.baseName+": "+err.Error())
		} else {
			if p.mxcliType == "imagecollection" {
				mdl = summarizeImageCollection(mdl, baseImages, wholeCollection)
			}
			out.unit.BeforeMdl = mdl
		}
	}

	if p.unit.ChangeKind != "Deleted" && p.headName != "" {
		mdl, err := d.Describe(ctx, mxcli.DescribeRequest{
			MprPath: headMpr, UnitType: p.mxcliType, QualifiedName: p.headName,
		})
		if err != nil {
			out.warnings = append(out.warnings, "describe head "+p.headName+": "+err.Error())
		} else {
			if p.mxcliType == "imagecollection" {
				mdl = summarizeImageCollection(mdl, headImages, wholeCollection)
			}
			out.unit.AfterMdl = mdl
		}
	}

	out.unit.TokenEstimate = tokenEstimate(out.unit.BeforeMdl, out.unit.AfterMdl, string(p.unit.StructuralDelta))
	return out
}

// ---------------------------------------------------------------------------
// Step 9 — token estimate
// ---------------------------------------------------------------------------

// tokenEstimateDivisor is manual §1.5's explicit placeholder — "measure on
// your own corpus later". It only has to be right enough to make batching
// decisions; the model API returns exact counts anyway.
const tokenEstimateDivisor = 3.6

func tokenEstimate(parts ...string) int {
	total := 0
	for _, p := range parts {
		total += len(p)
	}
	return int(float64(total) / tokenEstimateDivisor)
}

// ---------------------------------------------------------------------------
// Naive path (unchanged behaviour, now reached only via the escape hatch)
// ---------------------------------------------------------------------------

type legacyDescribeOutcome struct {
	result  unitResult
	warning string
}

func describeAll(ctx context.Context, d Deps, mprPath string, units []unitRequest) ([]unitResult, []string) {
	if len(units) == 0 {
		return nil, nil
	}

	outcomes := make([]legacyDescribeOutcome, len(units))

	var wg sync.WaitGroup
	wg.Add(len(units))
	for i, u := range units {
		go func(i int, u unitRequest) {
			defer wg.Done()
			mdl, err := d.Describe(ctx, mxcli.DescribeRequest{
				MprPath: mprPath, UnitType: u.UnitType, QualifiedName: u.QualifiedName,
			})
			res := unitResult{QualifiedName: u.QualifiedName}
			var warn string
			if err != nil {
				res.Warning = err.Error()
				warn = u.QualifiedName + ": " + err.Error()
			} else {
				res.Mdl = mdl
			}
			outcomes[i] = legacyDescribeOutcome{result: res, warning: warn}
		}(i, u)
	}
	wg.Wait()

	results := make([]unitResult, len(outcomes))
	var warnings []string
	for i, o := range outcomes {
		results[i] = o.result
		if o.warning != "" {
			warnings = append(warnings, o.warning)
		}
	}
	return results, warnings
}

// enumerate lists units across mxcli.DefaultUnitTypes — the naive path.
//
// modules is optional. Empty means every module — one unscoped ListUnits call
// per type. A non-empty list scopes each type to just those modules, which
// costs one ListUnits call per (type, module) pair but returns far fewer units
// downstream, since every extra unit here is an extra `mxcli describe`
// subprocess spawn later in the same request.
func enumerate(ctx context.Context, d Deps, mprPath string, modules []string) ([]unitRequest, error) {
	scopes := modules
	if len(scopes) == 0 {
		scopes = []string{""} // one unscoped pass per type — every module
	}

	var all []unitRequest
	for _, unitType := range mxcli.DefaultUnitTypes {
		for _, module := range scopes {
			units, err := d.ListUnits(ctx, mprPath, unitType, module)
			if err != nil {
				return nil, fmt.Errorf("list %s (module=%q): %w", unitType, module, err)
			}
			for _, u := range units {
				all = append(all, unitRequest{UnitType: unitType, QualifiedName: u.QualifiedName})
			}
		}
	}
	return all, nil
}
