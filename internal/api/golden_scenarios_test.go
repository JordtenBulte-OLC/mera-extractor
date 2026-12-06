// internal/api/golden_scenarios_test.go
package api

import (
	"context"
	"encoding/json"
	"errors"

	"mera-extractor/internal/gitops"
	"mera-extractor/internal/mx"
	"mera-extractor/internal/mxcli"
)

// goldenScenarios set up a harness and return the request body. Their
// testdata/golden/sync-<name>.txt files were captured from the synchronous
// /extract handler on 2026-12-06, before stage 9 Phase 3 made it a job: the
// first line is the HTTP status it answered with, the rest its exact body.
// TestJobs_ResultMatchesTheOldSyncBody holds the async flow to them.
var goldenScenarios = map[string]func(h *harness) string{
	"diff": func(h *harness) string {
		h.setDiff(
			mx.UnitDifference{Type: "Microflows$Microflow", ID: "id-add", Change: "Added", Raw: json.RawMessage(`{"change":"Added"}`)},
			mx.UnitDifference{Type: "Microflows$Microflow", ID: "id-mod", Change: "Modified", Raw: json.RawMessage(`{"change":"Modified"}`)},
			mx.UnitDifference{Type: "Microflows$Microflow", ID: "id-del", Change: "Deleted", Raw: json.RawMessage(`{"change":"Deleted"}`)},
		)
		h.setNames(
			map[string]mx.ResolvedUnit{"id-mod": mf("id-mod", "Sales.ACT_Modified"), "id-del": mf("id-del", "Sales.ACT_Deleted")},
			map[string]mx.ResolvedUnit{"id-add": mf("id-add", "Sales.ACT_Added"), "id-mod": mf("id-mod", "Sales.ACT_Modified")},
		)
		// Characters encoding/json escapes, so a re-encode would show.
		h.srv.Deps.Describe = func(ctx context.Context, req mxcli.DescribeRequest) (string, error) {
			return "MDL(" + req.QualifiedName + ") if a < b && c > d then 'é'", nil
		}
		return `{"requestId":"req-golden","repoUrl":"https://git.example/x.git","baseSha":"aaaaaaa","headSha":"bbbbbbb"}`
	},
	"naive": func(h *harness) string {
		return `{"requestId":"req-naive","repoUrl":"https://git.example/x.git","baseSha":"aaaaaaa","headSha":"bbbbbbb",
		         "units":[{"unitType":"microflow","qualifiedName":"Sales.ACT_One"}]}`
	},
	"clone-fails": func(h *harness) string {
		h.srv.Deps.CloneBoth = func(context.Context, string, gitops.CloneBothRequest) (gitops.CloneBothResult, error) {
			return gitops.CloneBothResult{}, errors.New("git fetch: repository not found")
		}
		return `{"requestId":"req-502","repoUrl":"https://git.example/x.git","baseSha":"aaaaaaa","headSha":"bbbbbbb"}`
	},
	"unsupported-version": func(h *harness) string {
		h.srv.Deps.Diff = func(context.Context, mx.Binary, string, string, string) (mx.DiffResult, error) {
			return mx.DiffResult{}, &mx.ErrUnsupportedMendixVersion{Stderr: "Mendix version 9.24 is not supported"}
		}
		return `{"requestId":"req-422","repoUrl":"https://git.example/x.git","baseSha":"aaaaaaa","headSha":"bbbbbbb"}`
	},
}
