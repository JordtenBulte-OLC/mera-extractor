# MERA — Session Status

**Read this first in a new session.** Living status doc: where we are, what's next, and the environment facts you need to run anything. The other docs are reference material this points into.

Last substantive update: 2026-12-06. **Domain models and project-level documents now come out as one reviewable unit per entity, association, user role, demo user and navigation profile, with MDL**, and Stage 8 follow-ups 1, 3, 4 and 5 are closed (see §3, first two entries). Before that, 2026-10-22: the nameless-change-units bug was fixed and verified on both repos. Before that, 2026-08-23: Stage 8 complete and verified end to end against the real Team Server repo.

## The doc map

| Doc | What it's for |
|---|---|
| `MERA-redesign-architecture.md` | The design spine (rev 2). All six decisions, all five agent definitions, the finding schema, the domain model, phasing. |
| `MERA-implementation-manual.md` | The build guide. §1.3 (mx version matrix + Dockerfile), §1.4 (the frozen `/extract` REST contract), §1.5 (the 14-step extraction algorithm). **Parts 2–9 are the entire, still-unbuilt Mendix side** — that is where the work goes next. |
| `MERA-stage9.md` | The active stage: hosting, authentication and admin endpoints. Phase checklists with Build/Verify items. |

`MERA-stage8.md`, the completed record of Stage 8 (the proving run, confirmed `mx` tool facts, the named failure modes, what each step landed), was removed on 2026-12-06 once Stage 9 started. Its conclusions live in the design notes. The full text is in git: `git show d5f329d:.ai-context/MERA-stage8.md`. Links to it below and in other docs point there.
| `MERA-extractor-design-notes.md` | Why the extractor's Go code is shaped the way it is. Package split, concurrency, mxcli/git gotchas, the `/extract` pipeline. No source listings — the repo is the source of truth for code. |

---

## 1. Where things stand

**The extractor sidecar is feature-complete for its first real job.** A Go HTTP service with `GET /health` and `POST /extract`. (`POST /describe` and `POST /clone` were removed on 2026-12-06 in stage 9 Phase 1: unused by MERA and the riskiest endpoints to expose.) `POST /extract` now does **real change detection**: it clones two commits as git worktrees, diffs them with `mx diff`, resolves each changed unit's GUID to a qualified name via `mx dump-mpr`, renders before/after MDL for only the changed units via `mxcli describe`, and adds per-file text diffs for `javasource`/`theme`/`deployment`/`*.json`.

Proven on 2026-08-23 against the real repo: **2 change units instead of 1,037**, both named, both with real MDL, in 35 seconds. Full output in `MERA-stage8.md` §1 *(removed, in git at `d5f329d`)*.

**The naive full-enumeration path still exists** behind the explicit `units`/`modules` escape hatch, running against the head worktree and returning the pre-Stage-8 response shape unchanged.

**The mx binary acquisition / trim / Docker track is CLOSED.** `scripts/fetch-mx.sh add-trimmed-version <version>` downloads, trims and validates a Mendix version in one call, driven per line of `mx-versions.txt` from a dedicated `mx-fetch` Docker build stage. 1.6G tarball → 164M finalized for 11.13.0. The script's own `TRIM_CANDIDATES` header comment holds the full list of what was cut, what is confirmed load-bearing and must not be re-attempted, and how each was validated. **Don't re-derive any of that — read the script.**

**Concurrency is done and confirmed.** A single global semaphore in `internal/mxcli` gates every subprocess call process-wide. Race-tested. Story and reasoning: `MERA-extractor-design-notes.md` §3.

**No work has started on the Mendix side of MERA.** Everything so far is the extractor sidecar.

---

## 2. Next

**The Mendix side is the whole remaining project.** Manual Parts 2 onward. Two things worth doing first:

1. **Manual §M2 — the Anthropic SDK smoke test.** A twenty-minute job that de-risks the entire Java side. Nothing depends on it, so it can happen in parallel with anything.
2. **Cheap Stage 8 follow-ups**, each one integration run (from `MERA-stage8.md` §6 *(removed, in git at `d5f329d`)*; the two contract items from that list are under §3 "Not blocking"):
   - ~~A commit pair touching a **page** settles whether `mx diff` speaks `Forms$Page` or `Pages$Page`~~ — **settled 2026-10-22: `Forms$Page`.** Dead `Pages$` keys deleted 2026-12-06.
   - A commit pair touching **javasource** proves `textDiffs` end to end — it has never returned a non-empty result from the real repo.
   - ~~`mxcli.Version` should return `v0.19.0`, not `"mxcli version v0.19.0 (2026-08-21T13:13:26Z)\n"`.~~ Done 2026-12-06.

---

## 3. Open items

**2026-12-16 (evening) — large app: clone now completes, `mx diff` fails with exit 129: out of memory (confirmed by Jord from the new stdout capture). Fix deferred: raise `mem_limit` (4g) or otherwise reduce mx's footprint.** With the 20m clone timeout the large app (`645638b6…`, `ce57d4d → 888cffc`) cloned in 7m48s (`base` 7m04s, `head` 9.5s), then `mx diff` exited 129 after 57.5s and the log said only `mx diff: failed: `. **Correction, logged:** `mx.Diff`'s errors carried stderr only, but mx writes its .NET exception dumps to stdout (known from show-version since earlier), so the reason was captured and dropped. Now the errors carry stdout then stderr (`Output`, 8 KB cap), and the mid-migration check searches both streams, which it could not before. A new log line after `prepare` gives base/head/mx versions. **Lead, unconfirmed:** container memory peaked at 3.76 GB of the 4 GB `mem_limit` (`memory.peak`, includes page cache; `oom_kill 0`). .NET caps its heap near 75% of the limit and throws `OutOfMemoryException` rather than being killed. **Next:** decide the memory fix (deferred by Jord on 2026-12-16). **Same evening, "GET returns nothing while running" (reported from MERA):** not reproduced. A live poll of the running container (build of 16:39) every 2 s answered `200 application/json` in 1–2 ms each time, with the current stage and step and every finished stage and step, changing as the run went. The gap is between the poll and MERA's page. Added so the extractor log can show it: a job's first running poll is now logged (`firstRunningPoll=true`), and the finished poll carries `runningPolls=N`. Rebuild, then check both after a MERA run.

**2026-12-16 (later) — missing Mendix version: one coded outcome, checked before the clone's slow part. Built, unit-tested and reproduced in a throwaway container.** Reported from the MERA side: an app on 10.24.26.123458 got no machine-readable "unsupported version" error, only a timeout. **The log says otherwise:** 10.24.26.123458 was installed at 15:27, and all three runs of that app failed in `clone` (`502` clone timeout, shown to MERA as `"internal error"`) before any version check. Still, the report's concerns were real: (1) a missing version was 422 with free text only (a server path and mx's own error text, no code), reached only after the full clone and `prepare`; (2) a version removed mid-start answered `503 …; retry`, a logged correction now. A never-installed version did NOT take the 503 path: the lease refuses only removed versions. **Now:** `error.code` `unsupportedMendixVersion` (422, with `requiredVersion` and `installedVersions`) and `cloneTimeout` (502), contract in `MERA-stage9.md`. A new `version` clone step reads head's lone `.mpr` with `mx show-version` right after the fetch; confirmed for real that this works without `mprcontents/`. Repro (head 11.11.0, only 11.13.0): before 422 free text after 13.3 s, after 422 coded after 5.1 s, no checkout. **Open:** rebuild the main container; capture `extract-poll-succeeded`/`-failed` again; ~~the clone timeout on the large app still needs `MERA_CLONE_TIMEOUT` raised~~: **default raised from 3m to 20m the same day.** The 3m was sized for the synchronous caller's 300s HTTP timeout, which no longer exists since Phase 3. It stays below `MERA_WORKSPACE_TTL` (30m), because a clone dir is only heartbeated once the clone returns, and main.go warns at startup otherwise. Also the same day: a live poll test proved steps reach the poll as they happen. MERA's all-at-once display is on the Mendix side (likely a single server-side polling microflow; the page only refreshes when it returns). At the very end of a run the poll now says `finishing`, not `starting`. **Not yet verified:** the large app completing end to end.

**2026-12-16 — clone stage now logs per-phase timings. Built and unit-tested; not yet seen on a real Team Server clone.** Two extractions of a much larger app (`645638b6…`, first time through the extractor) failed with `502: git [reset --hard --quiet]: context deadline exceeded` at exactly the 180s `MERA_CLONE_TIMEOUT`. The blob-less fetch had finished, so the time went on the lazy-blob checkout of the model, but the log could not say which side. `CloneBothRequest.OnStep` now reports `fetch`/`base`/`head`/`prefetch`, and the stages line shows them inside the stage: `stages=clone:3m0s(fetch:4.2s/base:2m55.8s)`. The job API's `stage` stays plain `clone`. **Open:** rebuild the container and rerun that pair to see which phase uses the time, then decide whether to raise `MERA_CLONE_TIMEOUT` (it must stay below the caller's 300s). **Same day: the job poll reports progress.** `GET /extract/{jobId}` now also returns `stageElapsedMs`, `step`/`stepElapsedMs` (clone's phases) and a `stages` timeline on every state, for the Mendix progress page. It is additive and unit-tested. A logged correction to `MERA-stage9.md`: its stage names (`mx-diff`) were never the real ones. **Open:** capture `extract-poll-*` in `testdata/contract/` again from a rebuilt container.

**2026-12-06 (stage 9 Phase 5) — Mendix versions and mxcli on volumes, installed at runtime. Built; three of four Verify items pass against the container.** The image no longer contains any Mendix version (321 MB). On a fresh volume the extractor installs mxcli and the seven `mx-versions.txt` versions itself, in about 10 minutes. Admins install and remove versions with `/admin/versions` and switch mxcli with `/admin/mxcli`. A real extraction on the runtime-installed 11.13.0 matched the pre-stage-9 baseline exactly. Two spec errors were logged as corrections: real `mx --help` exits 1, not 0, and `IsVersionLike` let `11.13.0/../../etc` through. **Open:** 11.16.0 is installed but stays `smoke` until a real extraction on an 11.16.0 commit pair (needs a repo on 11.16.0, e.g. MERA itself). Note: `docker compose down -v` now also drops the installed versions. Next is Phase 6.

**2026-12-06 (stage 9 Phase 4) — admin read endpoints, built and verified against the container.** `GET /admin/status`, `/admin/jobs[/{id}]`, `/admin/logs` (tail, `rid`/`contains` filters), and `/admin/logs/files[/{name}]`, all with the admin key only. Log file names are checked by `logrotate`'s own naming rule run as a round trip, so real `/proc/self/environ` traversal attempts get 400. The redaction check passes: no PAT or key fragment reaches the log. Status shows the build's git SHA if the image is built with `GIT_SHA=$(git rev-parse --short HEAD) docker compose up -d --build`. The admin job list stays empty until Phase 5. Next is Phase 5, mx and mxcli versions on volumes.

**2026-12-06 (stage 9 Phase 3) — async `/extract`, built and verified against the container.** `POST /extract` answers `202 {jobId,…}` at once, and the caller polls `GET /extract/{jobId}` until `succeeded` (the old body, byte for byte) or `failed` (the old status inside). **This changes the frozen contract** (manual §1.4, correction logged), so MERA must switch to polling before it can extract again (MERA plan, step 3). The cancellation rule changed: a run is cancelled when no poll arrives for `MERA_JOB_ABANDON_AFTER` (5m), and finished jobs live for `MERA_JOB_TTL` (30m). `MERA_MAX_JOBS` (2) caps concurrent runs with a 429. Verified: a real async extraction is byte-identical to the synchronous capture, and the integration tests pass through the async flow. Real contract captures for the Mendix side are in `testdata/contract/`. Still open: the Cloudflare >100 s check (Phase 6). Next is Phase 4, the admin endpoints.

**2026-12-06 (stage 9 Phase 2) — authentication, built and verified against the container.** Two bearer keys from Docker secrets: the service key for `/extract` and the full `/health`, the admin key for `/admin/*`. Keyless `/health` answers `{"status":…}` only. The extractor refuses to start without keys unless `MERA_AUTH_DISABLED=true`. **First run on a fresh checkout: `scripts/new-api-keys.sh`** (also in the README). The curl matrix, a real extraction (byte-identical to the Phase 1 capture) and a log scan for key fragments all pass. Logged corrections: manual §1.4's "short-lived token minted by Mendix" became static keys; stage 9 Phase 6's `chmod 600` secrets do not work with compose file secrets. Found on the way, not fixed: `respondError` hides 502 detail against its own comment (design notes §7 item 9). **Still open for Phase 2:** MERA sending the header (the Mendix side). Next is Phase 3, async `/extract`.

**2026-12-06 (stage 9 Phase 1) — `/clone` and `/describe` removed, verified.** Both handlers and their routes are gone, and so is `gitops.Clone` (the only code deadcode newly reported). Verified: `go test ./...` green, both paths `404` on the rebuilt container, and a real `/extract` of `13677c2 → c340a97` is byte-identical to a capture taken before the change. Next is Phase 2, authentication. See `MERA-stage9.md`.

**2026-12-06 (later) — domain model and project-level MDL, built and verified.** A `Modified DomainModels$DomainModel` is split into one ChangeUnit per changed entity or association. Attribute, access-rule, index, event-handler and validation-rule changes go on their entity, renames are resolved, and position-only moves are dropped. An added or deleted module's domain model (which `mx diff` gives no details for) is listed on the side where it exists. Project security becomes one unit per user role and demo user plus `AppSecurity`; settings and each changed navigation profile get MDL; and the project-level documents no longer produce "could not resolve" warnings. Decided with Jord: split rather than concatenate, because the ChangeUnit is the unit of review (architecture §2). Verified on real tools via a local git repo of probe commits (6/11/8/22 units, all named, MDL where expected, 0 warnings) and the three Team Server integration tests. Also found and fixed: **`ListUnits` never returned entity names** (mxcli's `show entities --json` uses an `"Entity"` field), which is why the escape hatch logged `describe entity ""` warnings, a logged correction. **Container rebuilt and running** after pinning the Dockerfile to `golang:1.27.3-bookworm`: the floating `golang:1.27` tag resolved to a cached 1.27.0 and had broken the build since the CVE bump (`9399ac5`). The image picked up **mxcli v0.35.0**, and the host was upgraded to match. Details: design notes §6, "Container units are split".

**2026-12-06 — Stage 8 follow-ups 1, 3, 4 and 5 closed, verified.** (1) The dead `Pages$` keys are gone. (3) `mxcli.Version` returns the bare tag. (5) `storageFormat` is read from the head `.mpr` with `mxcli show version` and is no longer empty. (4) Every entry in `diffTypeToMxcli` is now confirmed by real output. The method was a probe: two throwaway projects from `mx create-project`, one element of every kind added with mxcli, then `mx diff`, `dump-mpr` and `describe` on the result. That produced real type strings for 12 more document kinds and **four logged corrections**: a new module arrives as `Projects$ModuleImpl`, not `Projects$Module`, and `dump-mpr` rejected it, costing the module its name (now translated); `JavaScriptActions$JavaScriptAction` is describable in current mxcli; the nested `DomainModels$Entity`/`Association`/`Security$ModuleRole` keys can never match a diff; and AI model, agent and knowledge base share one type, `CustomBlobDocuments$CustomBlobDocument`, dispatched on `dump-mpr`'s `customDocumentType`. Verified with all three guarded integration tests on the test repo: `mxcliVersion="v0.29.0"`, `storageFormat="MPRv2"`, and the page pair still names and renders all units. `TestExtract_SparseCheckoutNames_Integration` had started failing because mxcli v0.29 writes a `.mxcli/` cache next to the `.mpr`. The test now allows it. Details: design notes §4 and §6. **The running container was not rebuilt.**

**2026-10-22 — `/extract` returned every change unit without name or MDL. Fixed (commit `dfae937`), verified.** Symptom: HTTP 200 with correct counts, but every unit had empty `qualifiedName`/`module` and no MDL. The prime suspect was the sparse checkout from `5aa371b`, and it turned out **innocent**. The real cause: for a page change, `mx diff` reports `Forms$Page` (storage name), and `resolveBothSides` passes the diff types to `dump-mpr --unit-type`. `dump-mpr` accepts only `Pages$Page`, so it rejected the *whole* call (exit 2), and every unit in the diff lost its name, not just the page. The cause was in the response warnings all along, but MERA didn't store them and the log only printed the count. Fix: `mx.dumpMprUnitTypes` rewrites `Forms$X` → `Pages$X`; a type `dump-mpr` still rejects is dropped and the call retried, so it costs only its own units. Every warning is now logged per line, and an `ERROR` line fires when no unit could be named. Verified: test-repo pair `13677c2 → c340a97` went from 6 warnings to 0; MERA app pair `f5b147e → ef25be9` went from 8 warnings and 17.7 KB to 0 warnings and 73 KB. New guarded test `TestExtract_SparseCheckoutNames_Integration` (needs `MERA_IT_NAMES_BASE_SHA`/`MERA_IT_NAMES_HEAD_SHA`, see §4). Details: design notes §6 correction.

**Open items left by that session — pick up here:**

1. ~~**DomainModel MDL — needs a decision first.**~~ **Done 2026-12-06**, see the entry above. ~~First step: capture a real diff of a commit that edits an entity.~~ **Confirmed 2026-12-06:** adding an entity and an attribute arrives as one `Modified DomainModels$DomainModel` with no MDL. The wrong reason in `knownNotDescribable` is corrected. mxcli v0.29 still has no MDL describe for a whole domain model (`domainmodel` renders an SVG/ELK diagram only). Option: describe each entity and association that mx diff's `changeDetails` name (`"Entity 'Probe.EmployeeRow'"`, `"Attribute 'Probe.Order.Total'"`). The same goes for the project-level documents (`Security$ProjectSecurity`, `Settings$ProjectSettings`, `Navigation$NavigationDocument`): no MDL, and no resolved name either, so each one adds a "could not resolve" warning.
2. **Flaky test:** `internal/workspace` `TestTrack_StopIsIdempotent` fails about 1 in 5 runs (`go test -count=20 -run TestTrack_StopIsIdempotent ./internal/workspace/` reproduces it): `TempDir RemoveAll cleanup: … clone-both-idem: directory not empty`. It looks like a heartbeat write racing the test's temp-dir cleanup after `stop()`. Unrelated to the fix above.
3. ~~**Dead `Pages$` keys in `diffTypeToMxcli`**~~ — deleted 2026-12-06.
4. ~~**Host mxcli is v0.19.0, container v0.27.0.**~~ Both are v0.29.0 as of 2026-12-06.
5. **`.env` has no `MERA_IT_NAMES_*` yet**, so the new integration test skips unless they're set by hand (values in §4).

**2026-10-18 — `/extract` timeout incident, fixed. Re-run verified 2026-10-21:** the marketplace pair `fb7a31b → 9062fac` completed in 44s, and `mx`/`mxcli` need nothing beyond the model files (see the 2026-10-22 entry above). A commit pair with several marketplace-module updates hit `cloneBothTimeout` (300s): the full base checkout pulled ~100 MB from Team Server at ~200 KB/s. Then the handler hung past its deadline, because the killed `git worktree add`'s descendants kept downloading and held the output pipe. Three fixes: (1) git runs in its own process group, killed whole on timeout, with `WaitDelay` as a backstop; compose gets `init: true`. (2) Worktrees are sparse, model only (`*.mpr`, `mprcontents/`), with a credentialed prefetch of exactly the blobs `TextDiffs` needs; `MERA_CLONE_TIMEOUT` makes the deadline configurable. (3) The healthcheck called `wget`, which the image doesn't have, so every container had always shown "unhealthy" — **correction, logged:** compose presented that check as working; it never was. Now it uses `curl`. Details in design notes. **Still to verify:** re-run that same commit pair from Mendix and confirm `mx`/`mxcli` need nothing beyond the model files.

**Not blocking, but real:**

- ~~**Demo user passwords travel in plaintext.**~~ **Fixed 2026-12-06:** every `structuralDelta` property whose name contains "password" (`Password`, `Admin password` seen for real) is masked as `***`, so the change still shows but the value never leaves. Verified with a real extract: none of the probe passwords appear in the response. Not covered: secrets in other shapes, e.g. a constant's default value holding a password.
- ~~**Image collections are huge.**~~ **Fixed 2026-12-06:** image collection MDL keeps only the images the diff names as changed, with each one's data replaced by format and size (`image POST_2 ( Data: <jpeg, 122,929 bytes, data omitted> )`) and a count of the unchanged images left out. The real collection went from 387 KB to 175 bytes. A safety net strips any long base64 string from that MDL, should mxcli change its format.

- ~~**`/clone`'s workDir is never reaped.**~~ Moot since 2026-12-06: `/clone` is removed (stage 9 Phase 1), and the workspace janitor reclaims anything a killed `/extract` leaves. Original text: Sits on disk until the container restarts. Fine for local testing, must be solved before unattended operation — this is what manual §1.8's leased workspaces exist for. `/extract` is fine; its whole lifecycle fits in one request.
- **`/health` queues behind the mxcli semaphore.** Arguably correct backpressure, but needs a decision if a deployment platform's liveness probe has a tight timeout.
- **`internal/mxcli` has only a concurrency test.** Its `run()` banner-stripping and error behaviour deserve a correctness test.
- **The error envelope and request auth shape don't match manual §1.4** — `{"error": "..."}` rather than `{requestId, error, detail, retryable}`, and flat `username`/`pat` rather than `auth: {kind, username, secret}`. Deliberately deferred; they are contract work in their own right.
- ~~**`storageFormat` is emitted empty**~~ — populated 2026-12-06 (`base`/`mine` turned out to be the input paths). Still not enforced: manual §1.5's `unsupportedStorageFormat` rejection of MPRv1 apps.
- **The finalized `.mx-binaries/11.13.0/` copy has not been re-diff-tested with all four trim rounds applied together.** Every real-diff validation happened incrementally against the scratch path. Before treating it as production-ready: `add-trimmed-version 11.13.0 --replace`, then re-run the diff tests against *that* exact copy.
- **The five `mx` subprocess calls in `/extract` run sequentially** and dominate the 35s. Both sides of `PrepareMpr` and `ResolveQualifiedNames` are independent and could run concurrently.
- **CI egress:** per manual §1.10, confirm whatever runner builds the image has real network access to `cdn.mendix.com` — the `mx-fetch` stage depends on it at build time.

**Open investigation — does the version matrix actually need to be per-version?**

Working hypothesis: `mx` may not meaningfully change within a major version, which would shrink or eliminate the matrix. The confirmed `-l` / `--loose-version-check` flag on `mx diff` is the direct lever. `mx analyze-mpr` is already confirmed version-agnostic (an 11.13.0 binary read an 11.10.0-authored file correctly).

1. ~~Download 11.13.0~~ — done.
2. ~~Download a second 11.x version~~ — done, 11.12.0 is installed alongside it.
3. Run `mx diff` against the same `.mpr` with both binaries, with and without `-l` — note whether the "wrong" binary refuses, silently misreads, or auto-converts.
4. Time permitting, repeat with a 10.x binary against a 10.x-era `.mpr`. The test app is 11.x, so this half likely needs a second, older test repo — flag that as a possible blocker rather than assuming one is on hand.
5. Record the result here and in manual §1.3.

Empirical by nature; nothing here can be reasoned out from documentation. Doesn't block anything if 11.13.0 covers the versions currently in scope.

---

## 4. Test data

- **Repo:** `https://git.api.mendix.com/b12ab91d-b0f7-42fa-b404-a2e86aa7f674.git`
- **App shape:** **1,037 units** (was 608 earlier in the project — it has grown). 16 modules, several from the Marketplace. `ReviewManagement` ~90 units, `Administration` ~19 (the escape-hatch integration test uses it because it is small).
- **Validated commit pairs:** one adding a single microflow; one combining an image add with the microflow add. The second is what proved Stage 8: it yields `Images$ImageCollection` (Modified) and `Microflows$Microflow` (Added), the latter resolving to `MxCliExtractor.ACT_Test_newMicroflow`.
- **Page-touching pair (2026-10-22):** `13677c27691d5c3536c4acd8cea20487ba7bfce9` → `c340a979835ba403fad4ac5cfd56b09b921f2937` (both Mendix 11.13.0): `Forms$Page` `ApplicationAdministration.Home_Web` Modified, 2 microflows (Modified + Added), 1 image collection. Set as `MERA_IT_NAMES_BASE_SHA`/`MERA_IT_NAMES_HEAD_SHA` for `TestExtract_SparseCheckoutNames_Integration`. Earlier commits (`02bb305` and before) are Mendix 11.11, so a diff across that boundary fails (exit 4).
- **No validated pair touches `javasource` or edits an entity** — the `textDiffs` follow-up in §2 and open item 1 in §3.
- **MERA's own app** (`cf4fd06d-…`, Mendix 11.12.x) is a second real repo; the `.env` PAT cannot read it.
- **Known-good commit:** `02bb30548e869706ee856a340e26354e5760e0d0`.
- **Avoid:** any commit capturing a Studio Pro version upgrade *in progress*. Note this is NOT the same as an app that merely contains a `Projects$ProjectConversion` unit — this app does, and diffs fine. See `MERA-stage8.md` §3 *(removed, in git at `d5f329d`)*.
- **Local clone for manual poking:** `~/mera/mera-repo`, with `git worktree add` checkouts at `/tmp/mera-base` and `/tmp/mera-head`.

---

## 5. Environment notes

- **PAT:** never written down here. `export MERA_PAT="..."` or `source ~/.mera-secrets.sh` each session. Clone via the interactive `pat` / `$MERA_PAT` username/password prompt — **never** embedded in the clone URL.
- **Go** via the official tarball at `/usr/local/go`. `mxcli` at `~/bin/mxcli`, currently **v0.19.0**. Work happens in `~/mera/` (WSL2 native filesystem).
- **`nproc` is 8** — the empirical ceiling for mxcli concurrency (25 workers performed no better).
- **`scripts/fetch-mx.sh`** scratch lives in `~/.mx-fetch-scratch` (override with `$MX_FETCH_SCRATCH`). Subcommands: `inspect`, `probe`, `trial-trim`, `deep-inspect`, `finalize [--replace]`, `add-trimmed-version <version> [--replace]`, `restore`, `clean`, `list`. Its health check uses `--help` (this CLI's parser rejects `--version`) and judges success by scanning for crash signatures rather than trusting the exit code, which is non-zero even for a valid `--help`.
- **`mx-versions.txt`** at the repo root is the version-matrix source of truth. **`.mx-binaries/` and `*.tar.gz` are gitignored.**
- **ICU:** Jord's Ubuntu offers only `libicu78`; the container base (`debian:bookworm-slim`) uses **`libicu72`** — don't assume 78 transfers. `DOTNET_SYSTEM_GLOBALIZATION_INVARIANT=1` is a structural dead end for this app: it hardcodes loading the real `en-us` culture at startup. Real ICU data is the only fix.
- **Docker:** builds and runs locally, not yet pushed or wired to CI. Use `docker buildx build` (or `DOCKER_BUILDKIT=1`) — it also builds the `build` and `mx-fetch` stages in parallel. Pass `-e MERA_MXCLI_CONCURRENCY=<n>` when testing concurrency; it isn't baked into the image.

### Running the tests

```bash
go test ./...                                  # hermetic, offline, ~10s

set -a; source .env; set +a                    # KEY=value, NO spaces around the =
export MERA_IT=1                               # assert this run must hit the network
go test ./... -count=1 -v -run Integration     # ~50s, real repo, real binaries
```

- **Nothing in Go reads `.env`** — not the standard library, not `go test`. Whatever loads yours in `main.go` does not apply here. `set -a` requires real shell syntax; `KEY = value` with spaces is not an assignment and silently gives you nothing. Verify with `env | grep '^MERA_'`.
- **`MERA_IT=1` belongs in the shell, not `.env`.** Without it a missing variable silently *skips*, and a skipped test prints `ok` in milliseconds — indistinguishable from one that passed. With it, a missing variable fails and names itself.
- **`MERA_MX_ROOT` should be an absolute path.** `go test` runs each package's binary with that package's own source directory as cwd, so a relative value resolves differently per package. The integration helper resolves relative values against the module root and validates `<root>/<version>/modeler/mx` before doing anything expensive, but absolute avoids the question.
- Optional: `MERA_IT_EXPECT_UNIT=MxCliExtractor.ACT_Test_newMicroflow` pins a known unit for the microflow-add pair.
- The integration run writes the full `/extract` response to `$TMPDIR/mera-extract-integration.json` — that is how to eyeball real MDL.

**WSL2 traps:**

- **Never work under `/mnt/c/`** — roughly 10× slower and confusing permission behaviour in containers. Stay in `~/`. Use VS Code's WSL extension for Windows-side editing.
- **CRLF line endings** break shell scripts inside containers. `git config --global core.autocrlf input` inside WSL.
- **`localhost` inside a container is the container.** To reach a service on the host, use `host.docker.internal`.
- **`docker build` caches aggressively.** If a change appears to have no effect, `--no-cache`. Always confirm which build a running container's tag points at before treating a missing file as a real bug.
- **Disk grows fast.** `docker system prune -a` when WSL's virtual disk balloons.

---

## 6. A standing note for future sessions

These docs accumulate session narration fast. When a track of work closes, fold its conclusions into the reference docs and delete the blow-by-blow rather than appending another "this session, continued further still" section. §1–§3 above should stay a snapshot, not a log.

Stage 8 produced three lessons worth carrying beyond it, all recorded in `MERA-extractor-design-notes.md`:

- **Overlapping observations are not confirming observations.** The claim that `mx diff` and `mx dump-mpr` share one type vocabulary was "proved" using the two types where both vocabularies happen to agree.
- **Detect on failure, don't predict it.** A pre-check derived from a proxy signal rejected every commit of a healthy app; the authoritative signal was the tool actually failing.
- **A test that skips looks exactly like a test that passes.** And a test built on an imagined output format will happily validate a parser that doesn't care about format either.