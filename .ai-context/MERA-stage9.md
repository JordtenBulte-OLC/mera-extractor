# MERA Stage 9 — Hosting, authentication and admin endpoints

Written 2026-12-06. The goal of this stage: colleagues can test MERA. The MERA
app runs in the Mendix Free Cloud, the extractor runs on Jord's own machine
behind a Cloudflare Tunnel with HTTPS, and an administrator manages Mendix
versions, the mxcli version and logs from inside MERA. Entra-managed hosting
comes later (Phase 7) and this stage is shaped so that step is a swap, not a
rewrite.

This is a spec, not a diff. Signatures, shapes, status codes and test cases
are given precisely. Every non-obvious choice
carries a **▶ Why**.

The Mendix side of the same work is planned separately, in the MERA repo:
`docs/plans/extractor-admin-ui.md`. The HTTP contract in §8 below is the
source of truth for both; change it here first.

**Order matters.** Phases 1–3 must be done before the extractor is reachable
from the internet. Phase 3 (async `/extract`) is not optional: see its
**▶ Why** — the synchronous contract cannot work through Cloudflare.

| Phase | What | Blocks |
|---|---|---|
| 1 | Remove `/clone` and `/describe` | nothing; do first, it shrinks the surface |
| 2 | Authentication middleware | going public |
| 3 | Async `/extract` (job + poll) | going public through Cloudflare |
| 4 | Admin: status, jobs, logs | MERA admin UI |
| 5 | Versions on a volume: install / remove mx, manage mxcli | MERA admin UI |
| 6 | Hosting: own machine + Cloudflare Tunnel + Access | colleagues testing |
| 7 | Later: Entra-managed hosting | — |

Same house rule as before: **a Build item is not ticked until its Verify
item has passed against real output.**

---

## Phase 1 — Remove `/clone` and `/describe`

MERA only calls `POST /extract` and `GET /health`. The other two endpoints
are leftovers from development and the riskiest ones to expose: `/clone`
clones any repo with any credentials and deliberately leaves the workspace
behind.

**▶ Why remove rather than protect:** an endpoint nobody calls cannot be
tested by real use, and an unused endpoint behind a key is still one key-leak
away from being a free git-clone service on your machine.

### Build
- [x] Delete `internal/api/clone.go` and `internal/api/describe.go`, and their
      two routes in `Server.Routes()`.
- [x] Remove whatever becomes dead code after that. Do not guess: run
      `go vet ./...` and `deadcode ./...` (`golang.org/x/tools/cmd/deadcode`)
      and only delete what they report. In particular, check whether
      `internal/mxcli/describe.go` and the `Deps` fields are still used by
      `/extract` before touching them.
      *Done 2026-12-06:* deadcode before vs. after differed by exactly one
      line, `gitops.Clone`; it was deleted with `CloneRequest`/`CloneResult`,
      which only it used. `mxcli.Describe` and every `Deps` field are still
      reached from `/extract` and stay. The six pre-existing deadcode reports
      (`mx.Analyze` and its two parsers, three `workspace.With*` options) are
      unrelated and untouched.
- [x] Workspace janitor: **keep it.** Its comment says it is "the only reaper
      for a standalone /clone" — that reason goes away, but it is still the
      backstop for a killed `/extract`. Update the comment in
      `docker-compose.yml` and in `workspace` so it no longer mentions `/clone`.
      *Done:* the `"clone-"` prefix the janitor matches is kept on purpose: it
      still covers `clone-both-*` and also reaps an old `clone-*` dir left on
      the volume by a pre-stage-9 build.
- [x] Docs: `/clone` and `/describe` are referenced in
      `MERA-implementation-manual.md`, `MERA-redesign-architecture.md`,
      `MERA-extractor-design-notes.md`, `MERA-extractor-gap-analysis.md`,
      `MERA-session-status.md`, `MERA-stage8.md`. Do not erase them; add a
      dated "Correction, logged 2026-12-…: removed in stage 9, because …" note
      where they are described.
      *Done:* notes added to the design notes (stage table and §7 item 1),
      the gap analysis (§3 endpoint table) and session status. Checked and
      **not** needing a note: the manual, the architecture doc and
      `MERA-stage8.md` never described these two endpoints. Their
      `/describe` mentions are the planned `/workspaces/{id}/describe`, a
      different endpoint.

### Verify
- [x] `go test ./...` green. (2026-12-06, plus `go vet ./...` clean.)
- [x] `curl -i -X POST localhost:8081/clone` and `/describe` → `404`.
      (2026-12-06, against the rebuilt container. The old build would have
      answered the same `{}` body with `502` and `200`.)
- [x] One real `/extract` against the 11.13.0 test app still returns the same
      ChangeUnits as before the change (compare against a captured response).
      (2026-12-06: pair `13677c2 → c340a97`, captured from the old container
      before the change and again from the rebuilt one: **byte-identical**,
      4 units, all named, 0 warnings, ~31 s each.)

---

## Phase 2 — Authentication

### Design

Two bearer keys, not one:

| Key | Env var | Allows |
|---|---|---|
| Service key | `MERA_API_KEY` | `POST /extract`, `GET /extract/{jobId}`, full `GET /health` |
| Admin key | `MERA_ADMIN_KEY` | everything under `/admin/` |

Sent as `Authorization: Bearer <key>`.

**▶ Why two keys:** every reviewer action in MERA uses the service key, so it
travels more and is more likely to leak (logs, a copied REST call). Leaking it
should allow extractions, not deleting Mendix versions. The split also maps
one-to-one onto the two Entra app roles in Phase 7 (`Extractor.Extract`,
`Extractor.Admin`), so MERA's calling code does not change shape later.

### Spec

- A small interface, so Phase 7 can add Entra tokens beside the static keys:

  ```go
  type Scope int // ScopeExtract, ScopeAdmin

  type Authenticator interface {
      // Authenticate returns the scopes the request carries, or an error.
      Authenticate(r *http.Request) (scopes []Scope, err error)
  }
  ```

  Phase 2 implements `staticKeys{extract, admin []byte}`. Phase 7 adds
  `entraJWT` and a `chain` that accepts either.
- Middleware `requireScope(s Scope, next http.Handler) http.Handler`, applied
  per route in `Routes()`. Not one global middleware.
  **▶ Why per route:** `/health` must stay reachable without a key (below), and
  a global check with an allow-list is the kind of thing that silently opens
  a new route nobody added to the list.
- Compare with `crypto/subtle.ConstantTimeCompare`, after checking lengths
  are equal; never `==`.
  **▶ Why:** `==` returns earlier the sooner the bytes differ, which leaks the
  key one byte at a time to anyone who can time the response.
- Key loading at startup, in this order: `MERA_API_KEY_FILE` (path, for Docker
  secrets), then `MERA_API_KEY`. Same for the admin key. Trim a trailing
  newline from files. Refuse keys shorter than 32 bytes.
- **Fail closed.** If either key is missing, the process exits at startup,
  unless `MERA_AUTH_DISABLED=true`, which logs a loud warning on every start.
  That escape hatch is for local Studio Pro F5 runs only.
  **▶ Why:** the dangerous failure is a container redeployed without its env
  file that comes up happily serving `/extract` to the internet.
- Responses: no or malformed header → `401` with
  `WWW-Authenticate: Bearer`; valid key but wrong scope → `403`. Body is the
  existing JSON error shape from `respond.go`, with no hint which key was
  expected.
- `GET /health` without a key → `{"status":"ok"}` or `{"status":"degraded"}`
  only. With the service or admin key → the full body as today.
  **▶ Why:** Cloudflare and Docker health checks need something keyless; the
  version list and the resolved `MxRoot` are reconnaissance for an attacker.
  The Docker healthcheck in `docker-compose.yml` keeps working unchanged.
- Logging: the access log must record `auth=ok|missing|invalid|forbidden` and
  the scope used. **Never** the header value. Ordering:
  `withAccessLog(mux-with-requireScope)`, so rejected requests are still
  logged.
- Behind Cloudflare, the client IP is `CF-Connecting-IP`; log it on `401`/`403`
  so a scan is visible. Only trust that header when `MERA_TRUST_CF=true`.

### Tests (table-driven)
- no header / `Basic …` / `Bearer` with empty key / wrong key / right key with
  wrong scope / right key → 401, 401, 401, 401, 403, 200.
- Key with trailing `\n` in the secret file is accepted.
- Startup with missing key and no `MERA_AUTH_DISABLED` → process returns an
  error (test the config loader, not `main`).
- `/health` with no key returns exactly one field.
- The access log line for a rejected request contains no part of the key
  (assert on the captured log buffer).

### Verify
- [x] The curl matrix above, against the running container.
      (2026-12-06. `/extract`: no header, `Basic`, `Bearer ` empty, wrong
      key → 401 with `WWW-Authenticate: Bearer`; admin key → 403; service
      key → through. `/health`: keyless → `{"status":"ok"}`; service or admin
      key → full body; wrong key → 401. A real extraction of
      `13677c2 → c340a97` with the service key is byte-identical to the Phase
      1 capture. No 16-character fragment of either key in the log files;
      every `←` line carries `auth=` and, where relevant, `scope=`. Missing
      key files → container refuses to start, as designed.)
- [ ] MERA still extracts once its side sends the header (MERA plan, step 2).

*Built 2026-12-06:* `internal/auth` (keys, scopes, loader), `internal/api/auth.go`
(per-route middleware), compose secrets + `scripts/new-api-keys.sh`, and
`scripts/verify-mx-matrix.sh` sending a key. Choices this spec left open, and
why: design notes §8. **One correction to Phase 6 below:** the secret files
cannot be `chmod 600` with compose file secrets (tested, see design notes §8).
The Phase 6 secrets item is otherwise already done for the two API keys; the
tunnel token is still to come.

---

## Phase 3 — Async `/extract`

### ▶ Why this is required, not a nice-to-have

Cloudflare closes a proxied request that has not received response headers
within **100 seconds** and returns `524` to the caller. That includes Tunnel
traffic, and on the Free plan it cannot be raised. Today `/extract` answers
only when the extraction is finished; MERA already waits up to 300 s, and a
slow Team Server link has taken longer than that (the 2026-10-30 incident in
`inflight.go`). Through Cloudflare, every real extraction would fail with 524
while the extractor kept working.

Azure Container Apps ingress has a similar cap (about 4 minutes), so Phase 7
needs this anyway.

This changes the **frozen `/extract` contract** (manual §1.4). Log it there
as a dated correction, with this reason.

### Contract

- `POST /extract` — same request body as today. Answers at once with
  `202 Accepted`:
  ```json
  { "jobId": "ex_7f3a…", "requestId": "<echoed>", "state": "running",
    "statusUrl": "/extract/ex_7f3a…" }
  ```
- `GET /extract/{jobId}` — scope Extract.
  - running → `200 {"jobId", "state":"running", "stage":"clone|mx-diff|describe|…", "elapsedMs"}`

    **Correction, logged 2026-12-16.** The stage names above were never what
    the code emitted. The real values are `starting`, `clone`, `prepare`,
    `diff`, `resolve`, `describe`, `textdiffs`, `version` and, on the
    `units`/`modules` escape hatch, `enumerate`, and finally `finishing` for the moment between the last stage and `succeeded`/`failed`. There is no `mx-diff`.
    **Added the same day, additive only** (for the Mendix progress page):
    - running polls also carry `stageElapsedMs`, and while the stage has
      steps, `step` and `stepElapsedMs`. Today only `clone` has steps:
      `fetch` (commits and trees), `base` and `head` (downloading each
      side's model, usually the slow part on a large app), `prefetch` (the
      changed text files).
    - every poll (running, succeeded, failed) carries `stages`, the timeline
      so far: `[{"name","elapsedMs","done","steps":[{"name","elapsedMs","done"}]}]`.
      On a failed job the last stage, and its last step, is where it failed.
    - stage and step times belong to the run. A job that joined a run
      already going sees the run's times, while its own `elapsedMs` counts
      from its own POST.

    **Error codes, added 2026-12-16.** A failed job's `error` object can
    carry a stable `code`. MERA matches on the code, never on the text:
    ```json
    {"jobId":"…","state":"failed","status":422,"stages":[…],
     "error":{"code":"unsupportedMendixVersion",
              "message":"the head commit is Mendix 11.11.0, which is not installed on this extractor; …",
              "error":"<same as message>",
              "requiredVersion":"11.11.0","installedVersions":["11.13.0"]}}
    ```
    | `code` | `status` | Meaning | Extra fields |
    |---|---|---|---|
    | `unsupportedMendixVersion` | 422 | No mx binary for the head commit's Mendix version (exact match only, manual §1.3: never a nearby version). The same outcome whether it is found right after the fetch (the `version` clone step) or later, and also when the version was removed while the run was starting. | `requiredVersion`, `installedVersions` (always present, `[]` when none) |
    | `cloneTimeout` | 502 | The clone did not finish within `MERA_CLONE_TIMEOUT`. `stages` shows which clone step ran out. | none |

    Without a code, `error` is the old `{"error": "…"}` and nothing else, 5xx
    text still masked as `"internal error"`. `error.error` stays for callers
    that read it, equal to `message` when there is a code.

    **Checked before the slow work.** After the fetch, the extractor
    downloads only head's root `.mpr` and runs `mx show-version` on it (the
    `version` clone step). It refuses a missing version before either model
    checkout. Confirmed for real: `mx show-version` reads a lone `.mpr`
    without `mprcontents/`, identically on mx 11.13.0 and 10.24.26. The check
    is best effort: if it cannot read the version, it is skipped and the old
    check after `prepare` decides, with the same answer.

    **Pre-flight from MERA.** `GET /health` **with the service key** lists
    `mxVersions`, the version directories actually on disk (`mx.ListVersions`,
    the same list the version check matches against, so the two cannot
    disagree). The strings are exactly what `requiredVersion` would contain
    for that version, e.g. `"11.13.0"` or `"10.24.26.123458"`. They are not
    always four-part build numbers: compare exact strings, nothing else.
    Without a key, `/health` answers `{"status"}` only.

    **Correction, logged 2026-12-16.** A head version removed through
    `DELETE /admin/versions` between the start of a run and its lease used to
    answer `503 "this mx version was removed while the request was starting;
    retry"`. A retry cannot bring a removed version back, and a 503 reads as
    "extractor busy", so it is now the `unsupportedMendixVersion` 422 above.
    The bootstrap binary's own lease still answers 503: a retry then picks
    another installed version.
  - done → `200 {"jobId", "state":"succeeded", "result": <exactly today's /extract response body>}`
  - failed → `200 {"jobId", "state":"failed", "status": <the HTTP status today's sync call would have used>, "error": {…same error shape…}}`
  - unknown or expired → `404`.

  **▶ Why `200` with a `state` field for a failed job:** the poll itself
  succeeded. Reusing the old status codes inside `status` keeps MERA's
  existing error handling meaningful, and a `500` on the poll stays reserved
  for "the poll endpoint itself broke".
- The `stage` value comes from the existing `stageTimer` — that is what the
  MERA progress page can show.

### Spec
- Build the job store on top of `extractFlights`, not beside it. The
  in-flight key (`extractKey`) already identifies a run; the job ID is a
  random handle onto one flight. Two identical POSTs get two job IDs that
  point at the same run.
  **▶ Why:** keeps the dedupe guarantee and the "credentials are part of the
  key" rule from `inflight.go` intact for free.
- **The cancellation rule changes.** Today a run is cancelled when its last
  waiting HTTP caller hangs up. With polling there is no waiting caller.
  New rule: a run is cancelled when no poll has arrived for
  `MERA_JOB_ABANDON_AFTER` (default 5m). Document this in the design notes,
  replacing the old rule, with a correction note.
- Finished jobs stay readable for `MERA_JOB_TTL` (default 30m), then are
  dropped. The store is in memory; a restart loses jobs, and MERA must treat
  `404` on a job it knows about as "extractor restarted, retry".
- **Only the job ID unlocks the result**, so make it 128 bits from
  `crypto/rand`, and never log it in full (log the first 8 characters).
  A poll that guesses an ID must not be feasible.
- Concurrency cap: at most `MERA_MAX_JOBS` (default 2) runs at once; beyond
  that `POST /extract` returns `429` with `Retry-After`.
  **▶ Why:** synchronous calls were naturally throttled by MERA's own threads;
  a 202 costs the caller nothing, so a retry loop can now start unlimited
  runs on a 4 GB machine.
- Keep a sync fallback for one release? **No.** One contract. MERA changes in
  the same stage (MERA plan, step 3).

### Tests
- POST returns 202 in under 100 ms with a fake slow `Deps.CloneBoth`.
- Poll sequence running → succeeded returns the same body the old sync
  handler produced (golden file from a captured real response).
- Two identical POSTs: two IDs, one `CloneBoth` call.
- No poll for longer than the abandon timeout → `CloneBoth`'s context is
  cancelled (fake clock or a short override).
- Unknown ID → 404; a finished job past TTL → 404.
- Third concurrent POST with `MERA_MAX_JOBS=2` → 429 with `Retry-After`.
- A panic inside the run → poll returns `state: failed`, server stays up.

### Verify
- [x] Real extraction of the 11.13.0 test app through the async flow.
      (2026-12-06, against the rebuilt container: POST answered `202` in
      1.4 ms; polls showed `clone → prepare → diff → resolve → describe`;
      `succeeded` after 36 s. The raw `result` is byte-identical to the Phase
      1 synchronous capture, 10,433 bytes with `requestId` normalised. Poll
      auth 401/403/200, unknown job 404, no full job ID in any log, running
      polls not logged. The three guarded integration tests also pass through
      the async flow against the real repo.)
- [ ] Through the Cloudflare hostname (Phase 6), an extraction that takes
      longer than 100 s completes.

*Built 2026-12-06:* `internal/api/jobs.go` on `inflight.go`; every test in the
Tests list above exists (`jobs_test.go`, `inflight_test.go`), the "same body"
golden captured from the synchronous handler before the change
(`internal/api/testdata/golden/`). Real captures for the MERA side:
`testdata/contract/` (429 not captured yet). Choices this spec left open, and
the cancellation-rule correction: design notes §9.

---

## Phase 4 — Admin: status, jobs, logs

All routes under `/admin/` need scope Admin.

### `GET /admin/status`
```json
{
  "status": "ok",
  "extractor": { "version": "<git sha via -ldflags>", "startedAt": "…", "uptimeSec": 0 },
  "mxcli": { "active": "0.x.y", "installed": ["0.x.y", "0.x.x"] },
  "mxVersions": ["11.13.0", "…"],
  "disk": {
    "work":  { "path": "/work",    "freeBytes": 0, "totalBytes": 0 },
    "mx":    { "path": "/opt/mx",  "freeBytes": 0, "totalBytes": 0, "usedBytes": 0 },
    "logs":  { "path": "/var/log/mera-extractor", "usedBytes": 0 }
  },
  "jobs": { "extractRunning": 0, "extractQueued": 0, "adminRunning": 0 },
  "warnings": []
}
```
- Disk numbers from `syscall.Statfs`; `usedBytes` of `/opt/mx` by walking it,
  cached for 60 s.
  **▶ Why cache:** walking seven mx trees on every dashboard refresh is
  thousands of `stat` calls.
- A warning when free space on `/work` or `/opt/mx` drops below
  `MERA_MIN_FREE_BYTES` (default 3 GiB) — the same threshold Phase 5 uses to
  refuse an install.

### `GET /admin/jobs` and `GET /admin/jobs/{id}`
Admin jobs (installs, removals, mxcli changes) — not extractions.
```json
{ "id": "adm_…", "kind": "mx-install|mx-remove|mxcli-install|mxcli-activate",
  "target": "11.16.0", "state": "queued|running|succeeded|failed",
  "createdAt": "…", "startedAt": "…", "finishedAt": "…",
  "error": "…", "logTail": ["last ≤200 lines of the job's output"] }
```
In memory; keep the last 50. A restart during a job loses it; Phase 5
cleans up whatever it left on disk.

### `GET /admin/logs`
Query: `lines` (default 500, max 5000), `rid` (request ID filter),
`contains` (plain substring, not a regex), `file` (default: current).
Returns `{"file": "extractor-2026-12-06.log", "lines": [...], "truncated": bool}`.

### `GET /admin/logs/files` and `GET /admin/logs/files/{name}`
List: `[{"name","sizeBytes","modifiedAt"}]`, newest first.
Download: `text/plain` stream with `Content-Disposition: attachment`.

- **`{name}` (and `?file=`) must match the rotated-file pattern exactly**
  (`^extractor-\d{4}-\d{2}-\d{2}(\.\d+)?\.log$`, or whatever
  `internal/logrotate` actually produces — reuse its rule, don't restate it)
  and is then joined to the log directory. Do not `filepath.Clean` a free
  path and hope.
  **▶ Why:** this is the classic path-traversal endpoint
  (`../../../proc/self/environ` holds the keys). A strict allow-list is the
  only check that cannot be argued with.
- Read the tail by seeking backwards from the end, not by loading a 10 MB file
  into memory per request.

### Redaction check (do this now, not later)
Logs are about to become readable over HTTP. Add a test that runs a full
fake `/extract` with a recognisable PAT and the API key, captures every log
line, and asserts neither string appears anywhere. If it ever fails, the fix
is at the log call site, not a filter on `/admin/logs`.

*Built and verified 2026-12-06.* Every test in the list below exists
(`internal/api/admin_test.go`, `internal/logrotate` `TestOwns`), plus a
mutation check of the traversal test. Against the rebuilt container: every
`/admin/*` route answers 401 / 403 / 200 for none / service / admin key; three
real `/proc/self/environ` traversal shapes give 400; status reports the real
version, the seven mx versions and 1.1 GiB under `/opt/mx`; a `rid` filter
returns one extraction's whole lifecycle. Real captures:
`testdata/contract/admin-*.json`. Decisions (lines 0/-1 → 400, above 5000 →
clamped) and the rest: design notes §10.

### Tests
- Every `/admin/*` route: no key 401, service key 403, admin key 200.
- `file=../x`, `file=extractor-2026-12-06.log/../../etc/passwd`, an encoded
  `%2e%2e` → 400 and nothing outside the log dir is opened.
- `lines=0`, `lines=-1`, `lines=999999` → clamped or 400; decide and test
  which.
- Tail of a file with an incomplete last line, and of an empty file.

---

## Phase 5 — Versions on a volume, install and remove at runtime

### Design change
Today the Mendix versions are built into the image from `mx-versions.txt`.
They move onto a named volume, `mera-mx` → `/opt/mx`, and are installed at
runtime by an admin job that runs the existing
`fetch-mx.sh add-trimmed-version`. The same happens for mxcli on
`mera-mxcli` → `/opt/mxcli`.

**▶ Why:** managing versions from MERA's UI means installing without a
rebuild. It also takes the 1.6 GB-per-version download out of the image
build, which is where the 100+ GB of Docker build cache on the dev machine
came from. A trimmed version is about 200 MB on the volume, so storage is no
longer a concern.

`mx-versions.txt` stays, with a new meaning: the **seed list**. On startup,
if `/opt/mx` holds no versions, an install job is queued for each line.
Record this change of meaning as a dated correction in the file's header and
in manual §1.3. `scripts/verify-mx-matrix.sh` keeps working (it probes
`/health`), but only after seeding has finished — give it a longer
`MERA_HEALTH_TIMEOUT` or have it poll `/admin/jobs`.

### Dockerfile
- The runtime stage needs what `fetch-mx.sh` needs: `curl`, `tar`, `gzip`,
  `libicu72` (already there), `coreutils`. Copy `scripts/fetch-mx.sh` to
  `/usr/local/lib/mera/fetch-mx.sh`.
- Drop the `mx-fetch` stage from the default target. Keep it as an optional
  `bundled` target for an offline image.
- Create `/opt/mx` and `/opt/mxcli` in the image and `chown 10001` them.
  **▶ Why:** a fresh named volume copies the ownership of the image directory
  it is mounted on; created as root, the `extractor` user cannot write to it
  and every install fails with a permission error that looks like a download
  problem.
- `fetch-mx.sh` scratch goes to `/work/.mx-fetch-scratch` (env
  `MX_FETCH_SCRATCH`), never to the container layer. Up to 1.6 GB per install.

### `GET /admin/versions`
```json
[{ "version": "11.13.0", "sizeBytes": 0, "installedAt": "…",
   "validation": "diff|smoke|none", "inUse": 0, "seed": true }]
```
`validation` and `installedAt` come from a small `/opt/mx/<v>/.mera.json`
written by the install job. Versions without that file (e.g. copied from an
old image) report `"validation":"none"`.

### `POST /admin/versions` `{"version":"11.16.0"}`
- `400` if not version-like. **Export and reuse** `mx.isVersionLike`; do not
  write a second validator.
  *Correction, logged 2026-12-06:* reused as asked, but it checked only the
  first two segments, so `11.13.0/../../etc` passed: a path traversal once the
  name comes from a request. Tightened in place (every character
  `[0-9A-Za-z.-]`), still the one validator.
- `409` if already installed, or if a job for that version is queued or
  running.
- `507 Insufficient Storage` if free space on `/work` or `/opt/mx` is below
  `MERA_MIN_FREE_BYTES`.
- Else `202 {"jobId": "adm_…"}`.

The job, in order:
1. Run `fetch-mx.sh add-trimmed-version <v>` with `MX_BINARIES_DIR` set to
   `/opt/mx/.staging-<v>-<jobId>` and a timeout (`MERA_MX_INSTALL_TIMEOUT`,
   default 30m). Stream stdout and stderr into the job's `logTail` and the
   main log.
2. **Smoke test:** the staged `modeler/mx` must start (reuse what
   `fetch-mx.sh probe` runs) and exit 0. Record `validation: "smoke"`.
   *Correction, logged 2026-12-06:* real `mx --help` exits **1** (so do
   `diff --help` and `--version`), on all seven versions, checked in the
   container. "Exit 0" would fail every real install. The smoke test accepts
   exit 0 or 1, never a signal, rejects the two crash signatures, and requires
   the help text to list a `diff` command. See design notes §11.
3. `os.Rename` the staged version tree to `/opt/mx/<v>`. Write `.mera.json`.
4. `fetch-mx.sh clean <v>` to drop the scratch.
5. On any failure: remove the staging dir and scratch, job `failed`.

**▶ Why stage under a dot-name and rename:** `mx.ListVersions` already skips
names that are not version-like and directories without `modeler/mx`, so a
half-installed `.staging-…` is invisible to `/extract` and `/health` by
construction, and `rename` within one volume is atomic. No locking needed
between the installer and the resolver.

**▶ Why `smoke`, not `validated`:** only 11.13.0 has been checked with a real
`mx diff` (session status). Starting is not the same as diffing correctly,
and the trim candidate list was built against 11.13.0's layout. The UI shows
the difference; a version is marked `diff` only by hand, via
`POST /admin/versions/{v}/validation {"validation":"diff"}` after a real
review checked out. Keep this honest rather than convenient.

One admin job runs at a time (one worker). **▶ Why:** two parallel installs
need 3+ GB of scratch and saturate the line a running extraction is also
using.

### `DELETE /admin/versions/{v}`
- `404` if not installed. `409` if it is the **last** installed version.
- `409` if `inUse > 0`. That needs a lease: the `/extract` run increments a
  per-version counter when it resolves its mx binary and decrements it when
  the run finishes.
  **▶ Why:** deleting files under a running .NET process is not safe on Linux
  just because open files survive unlink — mx loads assemblies lazily, so a
  later load fails halfway through an extraction.
- Otherwise rename to `/opt/mx/.trash-<v>-<ts>` (instantly invisible), then
  `RemoveAll` in the job, `202 {"jobId"}`.

### mxcli
- Layout: `/opt/mxcli/<version>/mxcli` plus a symlink `/opt/mxcli/current`.
  The `mxcli` package runs `MERA_MXCLI_BIN` (default `/opt/mxcli/current/mxcli`)
  instead of whatever `mxcli` is on `PATH`.
- `GET /admin/mxcli` → `{"active":"…","installed":[…]}`.
- `POST /admin/mxcli` `{"version":"v0.x.y"|"latest"}` → `202` job: download the
  release asset for the container's arch from GitHub into
  `/opt/mxcli/.staging-…`, verify the checksum if the release publishes one
  (record the SHA-256 in the job log either way), run `--version`, rename into
  place. It does **not** activate.
- `POST /admin/mxcli/activate` `{"version":"…"}` → swap `current` atomically:
  create `current.new` as a symlink, then `rename` it over `current`.
  Refuse while an extraction is running (`409`).
  **▶ Why install and activate are separate:** mxcli is alpha. You want the
  previous version one click away when a new release changes its output.
- `DELETE /admin/mxcli/{version}` → `409` for the active one.
- Seed: if `/opt/mxcli` is empty at startup, install `MXCLI_VERSION` (default
  `latest`) and activate it.

### Startup sweep
Remove `/opt/mx/.staging-*`, `/opt/mx/.trash-*`, `/opt/mxcli/.staging-*` and
`/work/.mx-fetch-scratch/*` left by a crash or restart mid-job. Log what was
removed.

### Tests
- `ListVersions` ignores `.staging-11.16.0-x` even when it contains
  `modeler/mx` (it already should — lock it in with a test).
- Install job with a fake `fetch-mx.sh` (a shell script in `testdata`) that:
  succeeds; exits 1; succeeds but produces no `modeler/mx`; hangs past the
  timeout. Assert the volume ends in the right state each time.
- 409 on duplicate install; 507 with a fake low-free-space `Statfs`.
- Delete while a fake run holds a lease → 409; after release → 202.
- Delete the last version → 409.
- mxcli activate is atomic: a reader resolving `current` in a loop during
  activation never sees a missing file.

*Built 2026-12-06.* Every test above exists (`internal/versions`,
`internal/api/adminversions_test.go`, `internal/mx` for the staging dirs),
plus mutation checks (without the process-group kill, the timeout test finds
the fake script's child alive). Image 321 MB, down from carrying seven
versions. Decisions and corrections: design notes §11.

### Verify
- [x] Fresh volume, start container → seed installs run, `/health` lists them.
      *2026-12-06:* mxcli v0.35.0 (sha256 matched GitHub's digest) in 5 s,
      then 11.15.0 … 11.10.0 in 65–92 s each, 160–164 MB each;
      `verify-mx-matrix.sh` waited on `/admin/jobs` and passed. A real
      extraction on the seeded 11.13.0 was byte-identical to the
      pre-stage-9 baseline (requestId aside).
- [ ] Install 11.16.0 (MERA itself is on 11.16.0 and it is not in the seed
      list today), then run a real extraction on an 11.16.0 commit pair. Only
      then mark it `diff`.
      *2026-12-06: installed* (68 s, smoke passed, the same 31 trim candidates
      moved aside as for 11.13.0, none absent). The extraction is open: it
      needs an 11.16.0 commit pair, and the integration repo is 11.13.0.
- [x] Remove a version while idle → gone from `/health`.
      *2026-12-06:* `DELETE 11.10.0` → 202, gone from `/health` before the
      job ran; reinstalled with `POST` afterwards.
- [x] Kill the container mid-install → restart → staging removed, no ghost
      version. *2026-12-06:* killed twice: mid-download (partial tarball in
      scratch) and mid-copy into staging (a 165 MB
      `.staging-11.15.0-…`). Each restart's sweep logged the removals;
      `/health` showed no 11.15.0 until its install completed.

---

## Phase 6 — Hosting on Jord's machine with Cloudflare Tunnel

### What it costs
Cloudflare Tunnel and Access are free (Access up to 50 users). A **named**
tunnel needs a domain whose DNS is on Cloudflare — about €10 a year, or use a
domain you already control. Do not use a quick tunnel (`trycloudflare.com`):
its URL changes on every restart and it has no Access support.

### Shape
```
MERA (Mendix Free Cloud) ──HTTPS──► Cloudflare edge (Access: service token, WAF)
                                          │  outbound-only tunnel
                                    cloudflared container
                                          │  compose network, plain HTTP
                                    extractor container :8080
```
No inbound port is opened on the router or Windows firewall.

### Build
- [ ] Add a `cloudflared` service to `docker-compose.yml`
      (`cloudflare/cloudflared`, `command: tunnel --no-autoupdate run`,
      token from a git-ignored secret file — never in the compose file). It
      reaches the extractor at `http://extractor:8080`.
- [ ] Change the extractor's port publish from `"8081:8080"` to
      `"127.0.0.1:8081:8080"`.
      **▶ Why:** keeps local Studio Pro F5 runs working while making sure the
      only path in from outside is the tunnel.
- [ ] Set `MERA_TRUST_CF=true` in the hosted profile only.
- [ ] Cloudflare dashboard: tunnel public hostname, e.g.
      `extractor.<your-domain>` → `http://extractor:8080`.
- [ ] Cloudflare Access application on that hostname, policy **Service Auth**
      with one service token for MERA. MERA then sends
      `CF-Access-Client-Id` and `CF-Access-Client-Secret` on every call, in
      addition to the bearer key.
      **▶ Why both:** Access stops unauthenticated traffic at Cloudflare's
      edge, so scans never reach your machine. The bearer key still protects
      the extractor if the tunnel is ever pointed elsewhere or Access is
      switched off by mistake. Two independent locks.
- [ ] A WAF custom rule (the free plan allows a few): block every path except
      `/health`, `/extract*` and `/admin/*`.
- [ ] Secrets: `MERA_API_KEY`, `MERA_ADMIN_KEY` and the tunnel token as files in
      a `secrets/` directory that is git-ignored and `chmod 600` (**correction,
      logged 2026-12-06:** `0644` files in a `0700` directory; `0600` makes them
      unreadable to the container, see design notes §8), wired through
      Docker secrets (`*_FILE` variables). Generate the keys with
      `openssl rand -base64 48`.
- [ ] Concurrency for the host: set `MERA_MXCLI_CONCURRENCY` and `cpus` to the
      cores you are willing to give away while you work on the same machine,
      and `MERA_MAX_JOBS=2`.

### Keeping it up on a desktop machine
- [ ] WSL: `systemd=true` in `/etc/wsl.conf`; `systemctl enable docker`, so the
      engine starts with WSL. Both containers have `restart: unless-stopped`.
- [ ] Start WSL at Windows logon with a Task Scheduler task that runs
      `wsl.exe -d Ubuntu` with a long-lived command, so the VM is up without
      a terminal open. Check with `wsl --list --running` after a reboot.
- [ ] `%UserProfile%\.wslconfig`: `memory=` at least 6GB (the extractor is
      capped at 4 GB; Docker and the tunnel need the rest), and check whether
      your WSL version supports `vmIdleTimeout` so an idle VM is not shut
      down between reviews.
- [ ] Windows power plan: no sleep while plugged in. **The extractor is offline
      whenever this machine is.** Tell testers; MERA shows it (MERA plan,
      step 5).
- [ ] Reclaim the dev machine's disk once: `docker builder prune` and remove
      old `mera-extractor:*` images (`docker system df` reported ~100 GB
      reclaimable on 2026-12-06).

### Verify
- [ ] From outside your network (phone hotspot):
      `curl https://extractor.<domain>/health` without the Access headers →
      blocked by Cloudflare; with Access headers but no bearer →
      `{"status":…}` only; with both → full body.
- [ ] `curl …/clone` → blocked by the WAF rule (never reaches the access log).
- [ ] A full review from the Free Cloud MERA that takes longer than 100 s.
- [ ] Reboot Windows, log in, do nothing: within two minutes `/health` answers.

---

## Phase 7 — Later: Entra-managed hosting

Not for now. Recorded so the earlier phases do not paint us into a corner.

- **Compute:** Azure Container Apps (or a small Linux VM if the 4 GB mx
  processes do not fit the consumption profile), image in Azure Container
  Registry. `/opt/mx` and `/opt/mxcli` on Azure Files; `/work` on local disk.
- **Authentication:** an app registration *MERA Extractor API* exposing app
  roles `Extractor.Extract` and `Extractor.Admin`. MERA's app registration
  gets those roles and requests a token with the OAuth client-credentials
  flow. The extractor adds an `entraJWT` authenticator: validate the signature
  against the tenant's JWKS, `iss`, `aud`, expiry, and map `roles` to scopes.
  Run `chain{entraJWT, staticKeys}` during the switch, then remove the static
  keys.
- **People:** MERA admins sign in to MERA with Entra SSO and use the same
  admin UI; nobody calls the extractor directly.
- **Cloudflare** is no longer needed; Container Apps ingress gives HTTPS. Its
  request timeout (about 4 minutes) is fine because of Phase 3.
- Logs can additionally go to Log Analytics; `/admin/logs` keeps working
  against the file on the volume.

---

## §8 — HTTP contract summary (source of truth for the MERA side)

| Method | Path | Scope | Success | Notable errors |
|---|---|---|---|---|
| GET | `/health` | none / Extract | 200 | — |
| POST | `/extract` | Extract | 202 `{jobId,…}` | 400, 401, 403, 429 |
| GET | `/extract/{jobId}` | Extract | 200 `{state,…}` | 404 |
| GET | `/admin/status` | Admin | 200 | 401, 403 |
| GET | `/admin/jobs` | Admin | 200 `[job]` | |
| GET | `/admin/jobs/{id}` | Admin | 200 `job` | 404 |
| GET | `/admin/logs` | Admin | 200 | 400 |
| GET | `/admin/logs/files` | Admin | 200 | |
| GET | `/admin/logs/files/{name}` | Admin | 200 text | 400, 404 |
| GET | `/admin/versions` | Admin | 200 | |
| POST | `/admin/versions` | Admin | 202 `{jobId}` | 400, 409, 507 |
| DELETE | `/admin/versions/{v}` | Admin | 202 `{jobId}` | 404, 409 |
| POST | `/admin/versions/{v}/validation` | Admin | 200 | 400, 404 |
| GET | `/admin/mxcli` | Admin | 200 | |
| POST | `/admin/mxcli` | Admin | 202 `{jobId}` | 400, 409 |
| POST | `/admin/mxcli/activate` | Admin | 200 | 404, 409 |
| DELETE | `/admin/mxcli/{version}` | Admin | 200 `{active,installed}` | 400, 404, 409 |

*Correction, logged 2026-12-07:* two mxcli rows differed from what Phase 5
built, and the build stands. `POST /admin/mxcli` has no `507`: the free-space
check guards mx installs (~1.6 GB of scratch), and an mxcli build is one
~120 MB file. `DELETE /admin/mxcli/{version}` answers `200` with the same body
as `GET /admin/mxcli`, not `202` with a job: it removes one directory, and a
job would only add a poll. Also: `POST /admin/mxcli/activate` returns that
same body; `503` (queue full, or a version removed mid-request) and `507` carry
a readable message, not "internal error" (design notes §11). Real responses:
`testdata/contract/admin-mxcli*.json`.

All errors use the existing JSON error shape from `respond.go`. Capture one
real response per endpoint into `testdata/contract/` once it exists — the
MERA side builds its JSON structures and import mappings from those
captures, not from this table.
