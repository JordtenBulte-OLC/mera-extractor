# MERA Extractor — Design Notes

**What this is:** the durable design decisions and hard-won gotchas behind the extractor sidecar's Go code. **The repository is the source of truth for the code itself** — this doc deliberately holds no source listings. It exists so a future session (or a new contributor) understands *why* the code is shaped the way it is, and doesn't re-make a mistake that has already been made and fixed.

Supersedes `MERA-extractor-getting-started.md` (Stages 1–4, deleted — a Docker/Go tutorial whose output has been replaced twice) and `MERA-extractor-restructure-and-extract.md` (Stages 5–7, deleted — the full Go source of every file, now redundant with the repo).

Stage history in one line each:

| Stage | What it did | Status |
|---|---|---|
| 1–4 | mxcli by hand → Go service with `/health` + `/describe` → Docker → deployment concepts | superseded |
| 5 | Restructured into `internal/` packages; added `/clone` and `/extract` (naive full enumeration) | landed |
| 6 | Per-request worker pool for `/extract` | **superseded by 7** |
| 7 | Global subprocess concurrency cap in `internal/mxcli` | landed, race-tested |
| 8 | Real change detection via `mx diff` | **landed**, verified end to end against the real repo — see `MERA-stage8.md` *(removed; in git: `git show d5f329d:.ai-context/MERA-stage8.md`)* |
| 9 | Hosting, authentication, admin endpoints | in progress — see `MERA-stage9.md` |

> **Correction, logged 2026-12-06.** `/describe` (stage 1–4) and `/clone` (stage 5) were **removed in stage 9**, together with `gitops.Clone`, which only `/clone` called. Why: MERA only ever calls `POST /extract` and `GET /health`; the other two were development leftovers and the riskiest endpoints to expose once the extractor becomes reachable from the internet. An endpoint nobody calls cannot be tested by real use, and one behind a key is still one key leak away from being a free git-clone service (`MERA-stage9.md` Phase 1). `mxcli.Describe` stays; `/extract` uses it. The service now serves only `GET /health` and `POST /extract`.

---

## 1. Package structure, and why

```
mera-extractor/
├── main.go          ← composition root. Config reading + ListenAndServe, nothing else.
└── internal/
    ├── api/         ← HTTP only: decode request, call domain, encode response
    ├── mxcli/       ← wraps the community mxcli binary. Knows nothing about HTTP.
    ├── gitops/      ← wraps git. Knows nothing about HTTP.
    └── mx/          ← wraps the official mx/mxbuild binaries. Knows nothing about HTTP.
```

Three rules hold this together, and Stage 8 follows all three:

**`internal/` is compiler-enforced, not a convention.** Go refuses to let code outside this module import anything under `internal/`. For a deployable service nobody is meant to import as a library, everything except `main.go` belongs there.

**Only `internal/api` imports `net/http`.** The binary-wrapper packages take Go structs and return Go structs or errors. This is what makes them testable without starting a server, and what makes a CLI harness (manual §1.9) nearly free — it imports the wrappers directly and never touches `api`.

**`main.go` is the one place concrete things get wired together.** If you're looking for where something is configured, it's there. Corollary: handlers are methods on a `Server` struct so they can receive config (`WorkRoot`, `MxRoot`) without package-level globals.

Naming: don't stutter the package into its contents — `mxcli.Describe()`, not `mxcli.MxcliDescribe()`.

**One binary per package.** `mxcli` (community tool: `describe`, `show`/`list`, `search`) and `mx` (Mendix's official CLI: `diff`, `dump-mpr`, `analyze-mpr`) are *different binaries* with confusingly similar names. They get separate packages named after the binary each wraps. Never fold one into the other.

---

## 2. Configuration is injected, never hardcoded

Two bugs this rule prevented, both real:

- **`/work` only exists inside the container** (created by `WORKDIR /work`). Hardcoding it means `/clone` and `/extract` work in Docker and crash under `go run .`. Fix: `MERA_WORK_ROOT` env var, defaulting to `os.TempDir()` locally, set to `/work` in the Dockerfile.
- **`App.mpr` is not a safe filename assumption** — the real test app is `MERA.mpr`. Glob for `*.mpr` in the checkout. (This has a second, nastier dimension — see §5.)

Same reasoning applies to `PORT` (default `8080`) and `MERA_MX_ROOT` (default `/opt/mx`). Container platforms split into two families: some *inject* `PORT` and require you to honour it (Cloud Run), others expect you to declare your listening port as static config (Azure Container Apps, Fargate, plain `docker run -p`). Reading the env var with a sensible default is correct for both.

### `MERA_MX_ROOT` has now caused three incidents

All three produced an error naming a path that looked correct to the person reading it:

1. **`/.mx-binaries`** — a leading slash makes it a directory at the *filesystem root*, not one in the working directory.
2. **A root one level too shallow.** `Resolve` expects `<root>/<version>/modeler/mx`, one deeper than manual §1.3's diagram shows, because the trimmed tree mirrors the tarball's `modeler/`+`runtime/` layout.
3. **`./.mx-binaries` under `go test`.** `go test` runs each package's binary with *that package's source directory* as the working directory — not the module root, and not where you typed the command. The same relative path resolved differently per package.

Two mitigations, both worth keeping:

- **`describeMxRoot` in `internal/api`** appends the resolved absolute path to any mx-root error (`"./.mx-binaries" (resolved to "/home/…/internal/api/.mx-binaries")`), so the message shows where the process actually looked. An already-absolute root prints unadorned.
- **`resolveMxRoot` in the integration test** expands a literal `~/`, resolves a relative path against the *module root* (nearest ancestor with a `go.mod`), stats it, and globs for `*/modeler/mx` — all before the 15-second clone, so a bad root fails in milliseconds with a diagnosis.

Prefer an absolute path in `.env`, and note `$HOME` is not expanded by every `.env` reader — spell it out.

---

## 3. The concurrency story — Stage 6 was wrong, Stage 7 fixed it

Worth keeping in full, because it's the most instructive mistake in this codebase.

**The workload.** 608 units took 2m39.8s sequentially, with `user`/`sys` time near zero — subprocess-wait bound, not CPU bound. Exactly the profile where concurrency pays. (The test app has since grown to 1,037 units; the shape of the measurement stands.)

**Stage 6: a per-request worker pool.** Fixed number of goroutines reading job indices off a shared channel; each writes only to its own slot in a pre-sized slice (disjoint slots → no mutex needed); `sync.WaitGroup`'s happens-before guarantee makes reading the slice after `Wait()` safe. Output order matches input order regardless of completion order. All of that reasoning is still correct and still in use.

**What real testing found wrong.** Two things:

1. `nproc` on this machine is 8, and forcing 25 workers performed the same or slightly worse. There is no benefit to running more `mxcli` processes than the machine can schedule.
2. **The cap was scoped to one HTTP request.** Two overlapping `/extract` calls each spun up their own pool of 8 and could together spawn 16 real processes on an 8-core box — the exact opposite of what a concurrency cap is supposed to guarantee.

**Stage 7: move the cap to where the resource actually lives.** Every function in `internal/mxcli` (`Describe`, `ListUnits`, `Version`) funnels through one `run()` helper, so a semaphore gating `run()` bounds every caller at once, across every request and endpoint. Two details worth preserving:

- **Acquire the semaphore slot *before* starting the per-call timeout.** The timeout is an execution budget, not a queue-wait budget. Queue wait is bounded instead by the caller's own `ctx`, via a `select` against `ctx.Done()`.
- **Default to `runtime.NumCPU()`**, overridable via `MERA_MXCLI_CONCURRENCY`. The caveat: inside a container with a CPU quota *below* the host's capacity, `NumCPU()` reports the host's count and overstates what you may use. That's what the env var is for.

**Why this global isn't a regression against the no-globals rule.** `WorkRoot`, `PORT`, and the old `ExtractConcurrency` are *configuration that could vary per instance* — globals hide that badly. The subprocess concurrency limit is a property of the one operating system this one process runs on: genuinely singleton, like a database connection pool. Modeling a real global resource as a global is correct.

**One ordering constraint.** `SetMaxConcurrent` swaps the semaphore channel outright rather than draining it. Call it exactly once, at startup, before `ListenAndServe` — a `run()` call already blocked on the *old* channel would hang forever. This is why it's documented as a startup-time knob, not a live-reloadable one; changing it while serving traffic needs a different data structure (`atomic.Pointer` with careful in-flight handling).

**Consequence for `/extract`.** With the cap enforced centrally, the dispatch loop no longer needs to know a limit exists: fire one goroutine per unit and let each block inside `mxcli.Describe` until a slot frees (or `ctx` cancels, which `run()`'s own `select` already handles). A burst of goroutines blocked on a channel receive costs a few KB of stack each — no need to throttle dispatch too.

**Proven, not assumed.** `internal/mxcli/concurrency_test.go` fires two overlapping 10-item bursts against a limit of 4 and asserts observed max concurrency never exceeds 4 — the exact cross-request property Stage 6 could not provide. Passes under `-race`.

---

## 4. mxcli gotchas

**The startup banner goes to stdout, not stderr.** `WARNING: This is a vibe-coded PoC...` and `Connected to: ...` are prepended to *every* subcommand's stdout, confirmed by surviving a plain pipe. There is no universal suppression flag — `--quiet` exists only on `search`, and the global `--json` flag doesn't suppress it either. This was silently corrupting every `Describe()` result from day one (invisible in MDL text, fatal to JSON parsing). Stripped centrally in `run()` so no caller has to think about it.

> **Fragility warning:** `stripBanner` matches alpha software's literal banner text, not a stable API. If output ever looks like it has stray text at the top again, check this first. If a real suppression flag ever appears in `mxcli --help`, prefer it.

**`describe` takes the singular unit type, `show` takes the plural.** `describe ... microflow` vs `show ... microflows`. Confirmed inconsistent, not a typo. The wrapper takes the singular form everywhere (matching `Describe`'s convention) and translates internally via a `pluralType` map — which returns an explicit error for an unmapped type rather than guessing.

**`show <type> --json` returns `"Qualified Name"` with a literal space** in the key. The struct tag must match exactly. Each unit type also carries type-specific extra fields (`McCabe`, `Params`, `Returns` for microflows); `encoding/json` ignores unmatched fields, so a minimal struct stays correct without modeling every schema.

**Scope enumeration at the CLI, not in Go.** `mxcli show <type> <moduleName>` scopes a listing to one module. Filtering the full result set in Go instead would pay the full listing cost *and* the full `describe` cost downstream for units you never wanted.

**Degrade per unit, never fail the batch.** One bad unit records a warning and the loop continues; the response is `200` with `mdl` for what worked and `warning` for what didn't. This is manual §1.4's core rule and the difference between MERA working on large legacy apps and falling over on exactly the ones that need it most.

**`--version` prints a sentence, not a version.** Confirmed from a real run: `"mxcli version v0.19.0 (2026-08-21T13:13:26Z)\n"` — prose prefix, build timestamp, trailing newline (v0.29.0 prints the same shape). Manual §1.4's `mxcliVersion` field wants a bare `v0.19.0`. **Fixed 2026-12-06:** `mxcli.Version` extracts the tag, so `/extract` and `/health` both report `v0.29.0`. Output with no tag is an error carrying the raw text, which the caller turns into a warning, so prose never lands in a field meant to be parsed. Verified in `TestExtract_Integration`.

**`describe` leaves a `.mxcli/` cache next to the `.mpr`** (`.mxcli/cache/`, `unit-index-2.idx`), seen with v0.29.0 on 2026-12-06. In `/extract` that is inside the request's worktree, so `Cleanup` removes it with everything else. It did break the "worktree is model-only" check in `TestExtract_SparseCheckoutNames_Integration`, which now allows `.mxcli`.

**The storage format comes from `mxcli show version`**, not from `mx`. `mxcli -p app.mpr -c "show version"` prints the `.mpr`'s own `_MetaData` table, including `MPR Format: v2`. `mxcli.StorageFormat` turns that into manual §1.4's `"MPRv2"`.

---

## 5. Git, credentials and worktrees

**The PAT never touches a URL.** It goes into a `0600` credential-helper file, passed to git via `GIT_CONFIG_KEY_0=credential.helper` / `GIT_CONFIG_VALUE_0=store --file=...`, and is removed the moment git no longer needs it. A URL-embedded credential ends up in `.git/config`, in process listings, and in error messages. `GIT_TERMINAL_PROMPT=0` prevents a bad credential from hanging forever on an interactive prompt instead of failing.

**Errors are redacted before they can reach a log or an HTTP response** — git sometimes echoes the remote URL back in its own errors.

**Every caller-supplied SHA is validated against `^[0-9a-fA-F]{7,64}$` before it reaches an argv.** Without this, a value beginning with `-` is read by git as a flag — `--upload-pack=...` on `fetch` is the classic escalation. This was a latent hole in `Clone` from Stage 5, found while writing `CloneBoth` and retrofitted to both. `TextDiffs` validates its revisions the same way.

**The `.mpr` filename problem has two layers.** Globbing for `*.mpr` handles the on-disk name. But the file also carries an *internal self-reference* that may not match: the test app is git-tracked as `MERA.mpr` while internally referring to `App.mpr`, and `mx` refuses to open it under the "wrong" name (`existing MPR contents refer to MPR file 'App.mpr'`). `mx.PrepareMpr` handles this by parsing that error and retrying against a renamed copy.

> Consequence for callers: **take the `.mpr` path from `PrepareMpr`'s return value, never from your own `FindMpr` call.** The two can legitimately differ, because the workaround copies the file to the demanded name. `CloneBoth` calls `FindMpr` on each worktree purely as fast-fail validation — so a missing model file is reported as "base worktree at `<sha>`" rather than surfacing three layers deep inside `mx` — and deliberately does not return the paths it found.

### `CloneBoth` — two commits side by side

`Clone` checks out one SHA into one directory. `mx diff` needs two, and needs both as real checkouts: **a loose `.mpr` sitting in a directory is not enough, because `git worktree add` requires a real repository.** That was confirmed the hard way and is a hard prerequisite, not an optimization.

The layout under the returned `WorkDir`:

```
repo.git/   bare object store — the only thing that talks to the network
base/       worktree, detached at BaseSha
head/       worktree, detached at HeadSha
```

**The repo is bare on purpose.** The Stage 8 plan originally implied worktrees nested under a normal checkout. Bare is better: nothing ever reads the *main* working tree, so having one means an empty directory something could accidentally be pointed at, and it raises the question of whether `git worktree add` behaves against an unborn `HEAD`. A bare repo removes both. `RepoDir` is returned alongside the worktrees because `TextDiffs` runs against it.

**`--detach` is passed explicitly.** Without it, `git worktree add <path> <commit-ish>` can DWIM a branch named after the path's basename. There is never a branch we want here.

**One `fetch`, both SHAs.** `fetch --filter=blob:none --no-tags origin <base> <head>` in a single call. Fetching by raw object name requires the server to allow unadvertised wants — Team Server does, which is what `Clone` has silently depended on since Stage 5. Worth knowing because a stock local git repo does *not*, which matters for testing (below).

**The credential file has to outlive the fetch — this is the non-obvious one.** Under `--filter=blob:none` the repository is a partial clone, and it is the *checkout* that pulls file contents. Both `worktree add` calls therefore hit the network authenticated. The `defer os.Remove(helperPath)` sits at function scope for exactly that reason; tightening it to just around the fetch would break both worktrees with missing-object errors.

Confirmed empirically rather than assumed: after `CloneBoth`, `repo.git/config` shows `repositoryformatversion = 1`, `remote.origin.promisor = true` and `remote.origin.partialclonefilter = blob:none`. So `git fetch --filter` *does* configure the promisor remote on its own — no explicit `git config extensions.partialClone` step is needed. If a real run ever fails with missing objects, printing that config block is the first diagnostic.

**`Cleanup` needed no change, and now has a test saying so.** The worktree administrative entries live in `repo.git/worktrees/{base,head}` — inside `WorkDir` — so the existing recursive `os.RemoveAll` takes the repo, both worktrees and the admin data in one pass. No `git worktree prune`, no `git worktree remove`. `TestCloneBoth_CleanupLeavesNothing` asserts both admin entries exist beforehand and that `workRoot` is empty afterwards, so a future refactor that moves the repo outside `WorkDir` fails loudly instead of leaking.

**Identical base and head is legal, not an error.** Two *detached* worktrees may sit at the same commit; the "already checked out" guard applies only to branches. An empty diff is a valid review input.

### `TextDiffs` — the non-model half of the commit

`git diff --unified=5 <base> <head> -- javasource theme deployment '*.json'`, run against the **bare repo** and split into one entry per file. Two subprocess calls, not N+1: `--name-status -z` for change kinds, one `--unified=5` for content split on the `diff --git ` header.

**No credentials are passed, and that is safe only because `CloneBoth` prefetched every blob `TextDiffs` will read.** Its last step is a `git diff --numstat -M base head -- <DefaultTextDiffPaths>` whose output is thrown away: computing line counts makes git batch-fetch exactly the changed blobs (and `-M`'s rename candidates) while the credential file still exists. If `TextDiffs` ever did need a lazy fetch it would fail, since `CloneBoth` removes the credential file before returning — so the prefetch must stay in step with `TextDiffs`' pathspecs and flags. `TestTextDiffs_WorksAgainstCloneBothsBareRepo` moves the source repo away before diffing, so a missing blob fails the test instead of being quietly fetched from the still-reachable `file://` remote.

> **Correction, logged 2026-10-18.** This paragraph used to say the guarantee came from both worktrees being checked out in full, *"which materialised every blob in both trees"*. True until the worktrees went sparse (below). The guarantee was accidental; it is now a deliberate step with a test that would catch losing it.

### Sparse, model-only worktrees (2026-10-18)

Each worktree is created `--no-checkout`, given a non-cone sparse set of `*.mpr` + `mprcontents/` (`gitops.modelPaths`), then populated with `reset --hard`. **Nothing else is checked out.** `mx` and `mxcli` are the only readers of the worktrees; `TextDiffs` reads the object store. So Java and SCSS changes are still reported — through `TextDiffs`, which needs only the *changed* blobs — while unchanged Java files, `userlib/` jars and `widgets/` packages are never downloaded at all.

**Why it was needed.** A commit with several marketplace-module updates (3,911 files at base) timed out: the full base checkout alone pulled ~100 MB at ~200 KB/s from Team Server and did not finish inside the 300s `cloneBothTimeout`. The model-only set also differs from the sparse list in the architecture doc's §4 (which adds `javasource/**`, `theme/**`, `deployment/**`): those folders would be downloaded in full, twice, to serve a reader that never looks at the worktree.

Confirmed on git 2.39.5 (the runtime image's version — the host's 2.53 is not what ships): sparse config is per-worktree (git turns on `extensions.worktreeConfig` itself, the bare repo is unaffected), each side's checkout is **one** batched lazy fetch, and the prefetch is one more. ~~**UNVERIFIED on a real app:** whether `mx`/`mxcli` read anything from the project directory besides the model.~~ **Verified 2026-10-22:** on the sparse worktrees, `show-version`, `diff`, `dump-mpr` and `mxcli describe` (microflow, page, image collection) all work against the real test app, and `TestExtract_SparseCheckoutNames_Integration` now asserts the worktree holds only the model and that names and MDL still come out. The sparse checkout was the first suspect for the nameless-units bug below (§6) and turned out innocent.

### Killing git on timeout

`exec.CommandContext` SIGKILLs only the direct child. A git command is a tree (`worktree add` → `reset --hard` → `fetch` → `remote-https` → `fetch-pack` → `index-pack`), and the survivors are re-parented — inside the container, to the extractor itself as PID 1. Worse, `CombinedOutput`'s `Wait` returns on pipe EOF, not process exit, and the survivors hold the pipes: the handler hung with no `←` log line for 9+ minutes after its deadline. Every git call now goes through `newGitCmd`: own process group, `Cancel` kills `-pgid`, `WaitDelay` 5s as the backstop. Compose also runs `init: true` so any other orphan (mx, mxcli, createdump) is reaped rather than left as a zombie of PID 1.

Two bugs the awkward cases caught, both worth remembering:

- **Git appends a trailing TAB to `--- a/` and `+++ b/` lines when and only when the path contains a space.** `theme/web/styles with space.css` came back with a tab attached and never matched its `--name-status` entry — silently mis-keying exactly the hand-authored theme files most worth reviewing. `trimDiffPath` handles it.
- **`-M` pairs an unrelated delete and add as a rename** when the two files are similar enough. That is correct git behaviour, not a bug, but it means an add+delete of near-identical files reports as one `Renamed` entry.

A single file's diff is capped at 256KB with an inline truncation marker: one regenerated theme bundle would otherwise land whole in an HTTP response and then in a model's context window.

### Making git code testable without a network

**`runGit` skips the `credential.helper` config when `helperPath` is empty**, and `writeCredentialHelper` returns `("", nil)` when no PAT was supplied. Configuring `store --file=` with an empty path makes git error rather than fall through to anonymous access. `Clone` always passes a real path, so its behaviour is unchanged — but this is what allows a test to point at a `file://` fixture repo with no credentials at all (`hostOf` rejects a `file://` URL by design, since it has no host).

**A local fixture repo needs two server-side settings**, and both are easy to miss:

- `uploadpack.allowAnySHA1InWant` — without it, `git fetch origin <sha>` is refused with *"Server does not allow request for unadvertised object"*. Stock git defaults to off.
- `uploadpack.allowFilter` — without it the server silently ignores `--filter=blob:none`, so the test passes while exercising a *full* fetch instead of the partial-clone path actually shipped. A green test that tests the wrong code path is worse than a red one.

Use a `file://` URL, not a bare path: a plain path triggers git's local-transport optimization and bypasses `upload-pack` entirely, which again means testing something other than what runs in production.

### Integration tests must not be able to skip silently

**`t.Skip` is invisible.** `go test ./...` prints `ok` in 0.006s for a package whose integration tests all skipped — indistinguishable from one where they ran and passed. Nothing in Go reads `.env` either, so forgetting `set -a; source .env; set +a` produces a green, instant, entirely hollow run. That is worse than a red one, and it happened.

`requireIntegrationEnv` (duplicated in `internal/api` and `internal/gitops`, since a test helper cannot cross a package boundary without becoming exported production code) gives three outcomes and no silent fourth:

| State | Behaviour |
|---|---|
| `MERA_IT=1` set | Must run — any missing variable is a **failure** naming it |
| Some variables set, others not | Half-configured — **failure** |
| Nothing set | Skip, printing the command that enables it |

It also logs `INTEGRATION: <repo>  <base>..<head>` on entry, so `-v` shows which commits were exercised — a stale `.env` pointing at the wrong pair is otherwise invisible.

> `MERA_IT=1` belongs in the shell, not in `.env`. Its job is to assert *this particular run* is meant to hit the network, which is exactly what `.env` cannot know. And `set -a` requires real shell syntax: `KEY = value` with spaces around the `=` is not an assignment and silently gives you nothing. Verify with `env | grep '^MERA_'` before blaming the code. For the editor's test runner, set `"go.testEnvFile": "${workspaceFolder}/.env"`.

---

## 6. The `/extract` pipeline

`handleExtract` runs: `CloneBoth` → `PrepareMpr` per side → version-matched binary → `Diff` → `ResolveQualifiedNames` per side → plan → targeted describe → `TextDiffs` → respond. Files: `internal/api/extract.go` and `internal/api/deps.go`, ~35 tests at 93.5% statement coverage, green under `-race`, and verified end to end against the real Team Server repo (see `MERA-stage8.md` §1, *(removed, in git at `d5f329d`)*).

### The `Deps` seam

Everything that shells out or touches the network reaches the handler through a `Deps` struct of **function fields**, held on `Server`.

Function fields rather than an interface, because a test almost never wants to fake all twelve — it overrides the two it cares about and the rest stay real. An interface would force every fake to implement the whole surface. `withDefaults()` fills each nil field with the real implementation, so **the zero value means "use the real tools"** and adding the seam cost exactly one new field on `Server`; `NewServer` and every existing construction site were untouched.

`withDefaults()` runs per request rather than in `NewServer`, so a `Server` built as a struct literal — which every test does — behaves identically to one from the constructor. `TestDepsWithDefaults_FillsEveryNil` walks the struct reflectively, so adding a field and forgetting its `withDefaults` line fails a test instead of nil-panicking in production.

This is not a regression against §1's no-globals rule: the seam is per-`Server` state, not a package-level variable, and it carries behaviour rather than configuration.

### The type-mapping problem — the crux of the stage

`mx diff` reports `Microflows$Microflow`. `mxcli describe` wants `microflow`. Nothing in Mendix's documentation maps between them, and **this translation is most of what makes targeted describe work at all.**

#### There are two vocabularies

```
mx dump-mpr    →  Pages$Page   Pages$Snippet
mx analyze-mpr →  Forms$Page   Forms$Snippet   Forms$Layout   Forms$BuildingBlock
```

`analyze-mpr` reports storage-level names, `dump-mpr` the current public metamodel names — Mendix evidently renamed the `Forms` namespace to `Pages` without changing what is on disk. Most types are spelled identically in both (`Microflows$Microflow`, `Images$ImageCollection`, `JavaActions$JavaAction`, `DomainModels$DomainModel`, `Projects$Folder`…).

~~**Which one `mx diff` speaks is still unknown.** Both spellings are mapped, so the code is correct either way~~

> **Correction, logged 2026-10-22.** `mx diff` speaks the **storage** vocabulary: a real page change came back as `Forms$Page` (mx 11.13.0). And "the code is correct either way" was false. The mapping in `diffTypeToMxcli` was fine, but `resolveBothSides` also hands the diff's type strings to `dump-mpr --unit-type`, and **`dump-mpr` accepts only `Pages$X` and rejects the whole call (exit 2, `Invalid unit type(s) 'Forms$Page'`) on a single storage name**. So any commit touching a page lost the names, and therefore the MDL, of *every* unit in the diff, and that ran unnoticed for days: the warnings said exactly why, but MERA did not store them and the log only printed their count. Fixed in `mx.dumpMprUnitTypes` (`Forms$X` → `Pages$X`; all five confirmed accepted). `ResolveQualifiedNames` also drops any type `dump-mpr` still rejects and retries once, so one unknown type now costs only its own units' names. The `Pages$Page`/`Pages$Snippet` keys in `diffTypeToMxcli` are now the dead half; they are harmless and were left in place.

> **An earlier revision of this section claimed the two tools share one vocabulary**, citing `Microflows$Microflow` and `Images$ImageCollection` appearing in both a real diff and a real dump. That evidence was worthless: those are exactly the types where the vocabularies agree, so they cannot discriminate. **Overlapping observations are not confirming observations** — the lesson generalises well beyond this map.

#### How the type strings were confirmed (2026-12-06)

Before 2026-12-06, most of the table was read off `dump-mpr` and `analyze-mpr` output, plus four pattern guesses. That still left the question this map depends on: **what does `mx diff` itself emit?** The answer came from a probe, not from the Team Server repo:

1. `mx create-project --app-name Probe --output-dir <dir>` makes a blank MPRv2 project. **Trap:** under the scratchpad's long path it fails with `PathTooLongException`, so use a short directory.
2. Copy it, then use mxcli (`mxcli -p head/Probe.mpr exec probe.mdl`) to add one element of every kind it can create, then edits, a rename, a delete, and project-level changes in a second round.
3. `mx diff` the copies, `mx dump-mpr` the types it reported, then `mxcli describe` every resulting name.

Both diffs are now fixtures (`internal/api/testdata/diff-probe-*.json`, BOM included), and `TestTypeTablesAreCoherent` fails if any type in them is unclassified. Repeat the probe whenever a new Mendix or mxcli version could add document types.

#### Three tiers, and the tiering is the design

**1. `diffTypeToMxcli` — confirmed.** Each key is confirmed three ways: `mx diff` reported it, `dump-mpr` named it, and `mxcli describe` (v0.29.0) rendered MDL for it. The keys are `Microflows$Microflow`, `Microflows$Nanoflow`, `Forms$Page`, `Forms$Snippet`, `Forms$Layout`, `Constants$Constant`, `Enumerations$Enumeration`, `JsonStructures$JsonStructure`, `JavaActions$JavaAction`, `JavaScriptActions$JavaScriptAction`, `Images$ImageCollection`, `Workflows$Workflow`, `Queues$Queue`→`taskqueue`, `ScheduledEvents$ScheduledEvent`, `RegularExpressions$RegularExpression`, `Menus$MenuDocument`→`menu`, `Rest$PublishedRestService`, `Rest$ConsumedRestService`, `Rest$ConsumedODataService`, `DatabaseConnector$DatabaseConnection` and `DataTransformers$DataTransformer`. Three more (`Forms$BuildingBlock`, `ImportMappings$ImportMapping`, `ExportMappings$ExportMapping`) are in the MERA app's `analyze-mpr` inventory, which uses the same storage vocabulary as `mx diff`, and describe rendered a real unit of each. They have not been seen in a diff yet.

`CustomBlobDocuments$CustomBlobDocument` is one storage type behind **three** mxcli types: an AI model, an agent and a knowledge base all came back under it. `dump-mpr`'s `customDocumentType` field (`agenteditor.model` / `.agent` / `.knowledgebase`) is what tells them apart. It travels on `mx.ResolvedUnit.CustomDocumentType` into `customDocumentTypeToMxcli`. An unknown value warns once, the same as an unknown diff type.

> **Correction, logged 2026-12-06.** This tier used to include four *nested* types, `DomainModels$Entity`, `DomainModels$Association`, `DomainModels$CrossAssociation` and `Security$ModuleRole`, "harmless if never hit". They are never hit: `mx diff` reports per storage unit. A new entity plus a new attribute arrived as one `Modified DomainModels$DomainModel`, and a new module role arrived as `Security$ModuleSecurity`. The keys are deleted, as are the dead `Pages$` keys from the 2026-10-22 correction above.

> An earlier revision asserted `Images$ImageCollection` had **no** mxcli equivalent. It does — `imagecollection` — and the real run rendered MDL for one. That error came from reasoning about the fixture instead of reading the tool's own help output.

**2. `knownNotDescribable` — expected to produce no MDL, with a reason.** `Projects$Folder`, `Projects$ModuleSettings`, `Security$ModuleSecurity`, `Projects$ProjectConversion`, `Forms$PageTemplate`, `CustomIcons$CustomIconCollection`, `Texts$SystemTextCollection`. (`DomainModels$DomainModel` and the three project-level documents were in this tier until later the same day; they are now split into reviewable units, see below.) Every one still ships its `structuralDelta`, and mx diff's `changeDetails` in it name what changed (`"Entity 'Probe.EmployeeRow'"`, `"Demo user 'demo_probe'"`).

> **`Projects$ModuleImpl` is not mapped, even though `mxcli describe module` exists.** That command renders the module's *entire contents* — a module-level change would drag in every unit of the module and reintroduce exactly the full-app enumeration this stage exists to eliminate. Its individual changed units are reported separately anyway. This is a decision, not an omission.

> **Correction, logged 2026-12-06 — three entries in this tier were wrong.** (a) The module key was `Projects$Module`, the `dump-mpr` spelling. `mx diff` says **`Projects$ModuleImpl`**, so every new module produced an "unrecognised type" warning. Worse, `dump-mpr` rejects `Projects$ModuleImpl` in `--unit-type` (exit 2), so the module unit also lost its name. `mx.dumpMprUnitTypes` now translates it to `Projects$Module`, which returns the same unit. (b) `JavaScriptActions$JavaScriptAction` was listed as "mxcli has no javascriptaction type". That was true of v0.19.0, and the current mxcli has one. It is now mapped. (c) `DomainModels$DomainModel`'s reason said entity and association changes "are reported as their own units". They are not, see tier 1's correction. **So today no domain model change carries MDL.** That is the biggest remaining gap in the payload (§7).

**3. Everything else — one warning per distinct type**, naming the exact string `mx` emitted and saying which table to add it to.

Separating tier 2 from tier 3 is what keeps the warning list actionable. If folders and domain models warned on every commit that touched one, the list would become noise and get ignored — and the *real* signal, an unrecognised type, would be lost in it.

**Completeness was never the goal; self-correction was.** An unclassified type still produces a `changeUnit` carrying type, changeKind, `structuralDelta` and a resolved name — just no MDL — and tells you exactly what to add. After the probe, nothing in the table is a guess any more. The four mxcli types the probe could not create (`rule`, `businesseventservice`, `publishedodataservice`, `consumedmcpservice`) are left out until a real commit names their type strings.

> The "roughly eighteen further mxcli types left out on purpose" paragraph that stood here is superseded: the probe produced real strings for most of them. Leaving them out until then was right. Guessing would have produced at least one wrong key (`Projects$Module`) and missed the custom-blob split entirely.

`TestTypeTablesAreCoherent` guards all of it: every mapped value must be a real mxcli describe type, no key may appear in both tables, keys must look like `Namespace$Type`, no `Pages$` key may come back, and every type in the two real probe diffs must be classified.

- **It returns a separate `legacyExtractResponse` type**, not the new struct with fields omitted. That way "the old response is unchanged" is guaranteed by the type system rather than by careful `omitempty` tagging, and a test asserts the new field names never appear in that body.

### Container units are split into reviewable units (2026-12-06)

`mx diff` reports per **storage** unit. Four storage units each hold many separately reviewable things: a module's `DomainModels$DomainModel`, `Security$ProjectSecurity`, `Settings$ProjectSettings` and `Navigation$NavigationDocument`. Until now each arrived as one unit with no MDL, so "an attribute was added" read as "the Sales domain model was modified". `expandContainerUnits` (`internal/api/expand.go`) runs between planning and describe, and replaces each with the units a finding can anchor to.

**▶ Why split rather than put concatenated MDL on the one unit:** architecture §2 makes the ChangeUnit *the unit of review*: findings, batching and the UI anchor on it, and `Sales.Order` is something a reviewer can act on where "the Sales domain model" is not. Decided with Jord on 2026-12-06. The cost: these units do not map one-to-one onto `mx diff` units. Their `unitType` is the element's own metamodel type (`DomainModels$Entity`, `DomainModels$Association`, `DomainModels$CrossAssociation`, `Security$UserRole`, `Security$DemoUser`, `Navigation$NavigationProfile`), and their `structuralDelta` is the parent unit's `mx diff` object with `changeDetails` cut down to just their own entries. The shape is the same as any other unit's.

What the 2026-12-06 probes showed, and what the code does with it:

- **Domain model, Modified.** `changeDetails` has one entry per changed element, described as `Kind 'Name'`. Eight kinds were seen: `Entity`, `Association`, `Cross-module association`, `Attribute 'M.E.A'`, and `Access rule` / `Index` / `Event handler` / `Validation rule of entity 'M.E'`. Entities and associations become units. The other kinds are grouped under their entity, because `describe entity` renders attributes, documentation, indexes, event handlers and access rules in one MDL block. An entry flagged `onlyVisualChanges` (a box moved on the diagram) is dropped. **Renames** show only as a `Name` property changing inside the element's entry, and the description already uses the new name. Each side is described by its own name. An entry of an unknown kind stays on a leftover domain model unit, without MDL, and adds one warning naming the kind.
- **Domain model, Added or Deleted** (a whole module): **`mx diff` gives no `changeDetails` at all.** The module's entities and associations are listed with mxcli on the side where they exist. That is a full listing, but only of a module that is entirely new or entirely gone.
- **Project security**: one unit per `User role 'X'` / `Demo user 'X'` entry (`describe userrole` / `demouser`). Anything else goes on one `AppSecurity` unit, described with `appsecurity`, which prints a plain-text summary, not MDL.
- **Settings**: `describe settings Settings`.
- **Navigation**: the diff says `Added Menu item` and not which profile. Every profile on either side is described (`mxcli list navigation` for the names), and a profile whose MDL is identical on both sides is dropped. If none differs, the original unit is reported without MDL, so the change is never lost.
- **Project-level names.** `dump-mpr` gives these documents no `$QualifiedName`, and their container (the project) is not in its output, so they used to produce a "could not resolve a qualified name" warning on every commit that touched them. They now get fixed names (`AppSecurity`, `Settings`, `Navigation`) instead.

Verified 2026-12-06 end to end on real tools: the probe rounds were committed to a local git repo and fed to a locally running extractor (`repoUrl: file://localhost/...` passes the URL check, which only requires a host). Four commit pairs returned 6, 11, 8 and 22 units, all named, with MDL where expected, and no warnings.

> **Correction, logged 2026-12-06 — `ListUnits` never returned entity names.** `mxcli show entities --json` has no `Module`/`Name`/`"Qualified Name"` fields, only `"Entity"` holding the qualified name (v0.29 and v0.35). `UnitSummary` assumed `"Qualified Name"` for every type, so every entity listed with an empty name. The escape hatch's module enumeration then asked for `describe entity ""` once per entity, and the 2026-12-06 integration run logged exactly that as warnings. `parseUnitList` now fills the common fields from `"Entity"`. Found while building the new-module listing above, which depends on it.

### What never leaves the extractor: passwords and image bytes (2026-12-06)

Everything in a ChangeUnit is headed for an LLM, so two kinds of content are cut at the source.

**Passwords (`redact.go`).** `mx diff` reports password properties in plaintext: `Admin password: '1' -> 'N3w-Admin-Passw0rd-XYZ'` and a demo user's `Password`, both seen for real. `maskSecrets` runs on every unit's raw diff object before anything else touches it, and masks the values of any property whose name contains "password", at any depth, as `***`. The entry itself stays, so the reviewer sees that a password was set or changed. An empty value stays empty, so "first set" and "removed" stay visible. Matching by name is deliberately broad, since masking a harmless property costs nothing. A diff object that cannot be parsed is dropped rather than passed through. mxcli's own MDL already masks the same values (`Password: '***'`), which is the precedent followed here.

**Image bytes (`images.go`).** `describe imagecollection` embeds every image of the collection as base64, so a 15-image collection rendered 387 KB, all of it unreviewable. The MDL now keeps only the images the diff names as changed (`Image 'X'` entries; a renamed image is found under its old name on the base side), each with its data replaced by `<jpeg, 122,929 bytes, data omitted>`. The format is sniffed from the file's magic bytes and the size computed from the base64 length, before the data is dropped. Unchanged images are counted in a comment; a collection added or deleted as a whole lists every image. A final pass replaces any quoted base64 run of 200+ characters, so a future change in mxcli's line format cannot let bytes back in. Real result: 387 KB → 175 bytes, asserted by both Team Server integration tests.

### Deliberately not done

Recording these so they read as decisions rather than oversights:

- **The error envelope.** Manual §1.4 specifies `{requestId, error, detail, retryable}`; `respondError` still emits `{"error": "..."}`.
- **Request auth shape.** Still flat `username`/`pat` rather than §1.4's `auth: {kind, username, secret}`, with `provider` and `options` absent. Changing it would break the current caller for no benefit yet.
- ~~**`storageFormat` is emitted empty.** `AnalyzeResult` does not expose it, and emitting `"MPRv2"` would fabricate a value in a field whose entire purpose is provenance.~~ **Done 2026-12-06:** read from the head `.mpr` with `mxcli show version` (§4), confirmed against an MPRv1 and an MPRv2 project and in `TestExtract_Integration`. `mx diff`'s top-level `base`/`mine` fields, the other candidate, are just the two input paths. If the read fails, the field is omitted and a warning is added. **Not done:** manual §1.5 step 6 rejects an MPRv1 app with `unsupportedStorageFormat`. Nothing enforces that yet.
- **`referenceGraph`** — manual §1.6, a later phase.

---

## 7. Still open

1. ~~**`/clone`'s workDir is never reaped.**~~ **Closed 2026-12-06:** first by the workspace janitor (which reclaims an idle clone dir after `MERA_WORKSPACE_TTL`), then for good when `/clone` was removed in stage 9. The janitor stays as the backstop for a killed `/extract`. Original text: Unlike `/extract` (whose whole lifecycle fits in one request, so `defer gitops.Cleanup` is correct), a standalone `/clone` deliberately outlives its request so the caller can use the checkout — and nothing currently cleans it up. It sits on disk until the container restarts. Fine for local testing; must be solved before this runs unattended. This is exactly what the leased-workspace TTL in manual §1.8 exists for. `CloneBoth` inherits the same exposure the moment anything calls it outside a single request.

2. **`/health` queues behind the semaphore.** It calls `mxcli.Version`, which funnels through the same gated `run()`, so under a fully-loaded extraction a health check can queue rather than returning instantly. Arguably correct backpressure — but if a deployment platform's liveness probe has a tight timeout this needs a decision. Options: a check that doesn't call `mxcli` at all, or exempt `Version` from the semaphore.

3. **`internal/mxcli` has only the concurrency test.** A correctness test for its `run()` banner-stripping and error behaviour is still worth writing. Everything else is well covered: `internal/api` 93.5%, `internal/gitops` 72.1%, `internal/mx` including real captured `analyze-mpr` and `mx diff` output as fixtures.

4. **`CloneBoth`'s 300s timeout is a guess** — 2.5× `Clone`'s budget for roughly 2× the work, plus slack. A package-level `var` so a test can shrink it. Replace with a measurement once real `/extract` calls run against apps larger than the test app's 1,037 units. Real numbers so far: `/extract` 35s, `CloneBoth` alone 13s.

5. ~~**`Forms$` vs `Pages$` is unresolved** (§6).~~ **Resolved 2026-10-22:** `mx diff` says `Forms$`, and the unresolved question was itself a live bug (see the correction in §6). The dead `Pages$` keys were deleted on 2026-12-06. ~~**Still open: DomainModel MDL.**~~ **Done 2026-12-06**, together with the project-level documents: see "Container units are split" in §6. What follows is the state before that, kept for the record. Confirmed 2026-12-06: every entity, attribute and association change arrives as one `Modified DomainModels$DomainModel`, which carries no MDL. mxcli v0.29 has no MDL describe for a whole domain model (`domainmodel` renders a diagram). One option is to describe each entity and association that mx diff's `changeDetails` name. The same probe also shows project-level documents (`Security$ProjectSecurity`, `Settings$ProjectSettings`, `Navigation$NavigationDocument`) come back without a qualified name. Their container is the project, which `dump-mpr` does not return, so each one adds a "could not resolve a qualified name" warning.

6. **`textDiffs` has never returned a non-empty result from the real repo.** Fully unit-tested against a local fixture, but the proving commit pair touched no `javasource`. Needs one run against a Java-touching pair.

7. ~~**`mxcli.Version` returns a sentence** (§4). Should return `v0.19.0`.~~ **Fixed 2026-12-06.**

8. **The `mx` calls in `/extract` run sequentially** — two `PrepareMpr`, then `Diff`, then two `ResolveQualifiedNames`: five .NET process startups back to back, and the measured 35s is mostly them. Both sides of `PrepareMpr` and of `ResolveQualifiedNames` are independent and could run concurrently, roughly halving the `mx` portion. Left sequential until a timing measurement says it matters; `internal/mx` has no semaphore, so this is free to parallelise when it does.
9. **`respondError` hides 502 detail, contrary to its own comment** (found 2026-12-06). The comment in `respond.go` says *"4xx and 502 stay verbatim"* because a git failure is upstream and already PAT-redacted, but the code replaces every status ≥ 500 with `"internal error"`, 502 included. Seen for real: a `/extract` against a non-existent repo answered `502 {"error":"internal error"}`. Either the comment or the `>=` is wrong. Decide which before MERA's error handling starts depending on the text. **Partly superseded 2026-12-16:** MERA should not depend on the text at all. A failed job now carries a stable `error.code` where the caller can act on it (`unsupportedMendixVersion` 422, `cloneTimeout` 502; `internal/api/failure.go`), and a coded failure's message is written by the extractor itself, so it is shown even on a 5xx. Uncoded failures keep the old masking. The comment-versus-code question for those is still open.

---

## 8. Authentication (stage 9 Phase 2, 2026-12-06)

Spec and test list: `MERA-stage9.md` Phase 2. This section records the shape and the choices the spec left open.

**Two packages.** `internal/auth` answers "which scopes does this request carry": `Scope`, the `Authenticator` interface, `StaticKeys`, and `Load` (env → `Config`). It knows no routes. `internal/api/auth.go` maps scopes onto routes: `requireScope` per route, and `optionalAuth` for `GET /health` only. Phase 7's `entraJWT` goes into `internal/auth` behind the same interface; `internal/api` should not change.

**Per route, never global.** Every route in `Routes()` names its scope. A new route without `requireScope` is visibly open in that one function, rather than silently open because nobody added it to an allow-list.

**Fail closed, three ways.**
- At startup: no keys and no `MERA_AUTH_DISABLED=true` → `auth.Load` errors and `main` exits. A `*_FILE` that is set but unreadable is an error, *not* a fallback to the plain variable. `MERA_AUTH_DISABLED=yes` (anything `strconv.ParseBool` rejects) is an error, not "off".
- In code: a `Server` whose `Auth` is nil uses `denyAll`, which rejects every key. Tests that are not about authentication set `auth.AllowAll()` explicitly.
- In compose: no `secrets/` files → compose will not start the container. Unreadable files → the extractor exits with `permission denied` (seen for real, below).

**Choices the spec left open:**
- **The two keys must differ.** Identical keys would make the service key, which MERA sends on every reviewer action, an admin key.
- **The admin key does not carry Extract.** It opens `/admin/*` and the full `/health`, nothing else. Admin key on `/extract` → 403.
- **A wrong key on `/health` is a 401**, not the short answer. The caller that sends a key is MERA, and a key MERA got wrong should fail on its first health check, not as a puzzling short `/health` followed by 401s on every `/extract`.
- **Keyless `/health` still computes the real status**, so the Docker healthcheck still goes unhealthy when it should; only the output is cut to `{"status":…}`.
- **What 401 vs. 403 vs. the log say.** Body is always the `respondError` shape, `{"error":"unauthorized"}` or `{"error":"forbidden"}`. The access log's `←` line carries `auth=ok|disabled|none|missing|invalid|forbidden` and `scope=`; `missing` = no header, `invalid` = anything else that fails (wrong scheme, empty, wrong key). `cfip=` is added on 401/403 only when `MERA_TRUST_CF=true`, parsed as an IP and logged as `invalid` otherwise.

**Docker secret file modes. Correction, logged 2026-12-06** against `MERA-stage9.md` Phase 6, which says the secret files are `chmod 600`. Without swarm, compose bind-mounts a file secret with its **host** owner and mode, and the `uid`/`mode` options are ignored. A `0600` file owned by the host user is unreadable for the container's uid 10001. Tested: the container restart-looped with `open /run/secrets/mera_api_key: permission denied` (and, correctly, did not start without auth). `scripts/new-api-keys.sh` therefore makes the files `0644` inside a `0700` `secrets/` directory: other host users cannot reach them, and the container can read its mounted copy.

**Local runs.** `.env` points `MERA_API_KEY_FILE`/`MERA_ADMIN_KEY_FILE` at the same `secrets/` files, so `go run .` from the repo root runs with auth on. The integration tests call handlers directly and need no key.

---

## 9. Async `/extract` (stage 9 Phase 3, 2026-12-06)

Spec, contract and why: `MERA-stage9.md` Phase 3 (Cloudflare closes a request with no response headers after 100 s). Code: `internal/api/jobs.go` on top of `inflight.go`.

**Shape.** `POST /extract` validates (a bad body is still a synchronous 400), then joins or starts a flight and answers `202 {jobId, requestId, state, statusUrl}` with a `Location` header. A job is a random handle onto a flight: two identical POSTs get two job IDs and one run, so the dedupe and the "credentials are part of the key" rule (`extractKey`) are unchanged. `GET /extract/{jobId}` answers `running` (with `stage` from the `stageTimer` and `elapsedMs`), `succeeded` (`result` is the old 200 body, byte for byte, with the job's own `requestId`), `failed` (`status` is the old HTTP status, `error` the old `{error}` body under the same 5xx masking rule, via `publicErrorMessage`), or 404.

**The cancellation rule changed. Correction, logged 2026-12-06.** Until now (only written down in `inflight.go`'s comments): *a shared run is cancelled when the last HTTP caller waiting on it hangs up.* With polling no caller waits. **New rule: a job not polled for `MERA_JOB_ABANDON_AFTER` (5m) is dropped; when the last job on a run is dropped, the run is cancelled** (`extractFlights.leave`). Every poll renews the job. A finished job stays readable for `MERA_JOB_TTL` (30m) from the end of the run; polling it does not extend that. Both limits are checked on every poll as well as by a background sweep, so a late poll gets 404 exactly at the limit, not up to a sweep interval later. A dropped run frees its `MERA_MAX_JOBS` slot at once.

**Choices the spec left open:**
- **The escape hatch is a job too.** "One contract" leaves no room for a synchronous `units`/`modules` path. It gets a flight key of its own (`naive:<jobId>`), so it is never shared and still counts against `MERA_MAX_JOBS`.
- **The cap counts runs, not jobs.** Joining a run that is already going costs nothing, so a POST identical to a running one is accepted even at the cap. Only starting a new run returns `429`, with `Retry-After: 30`.
- **Logging moved off the POST.** The POST's `←` line carries the request facts and `job=`. The run writes its own `extract done status=… path=… changeUnits=… stages=…` line under the starting request's `rid`, plus an unquoted `extract error: <status>: <err>` line on failure, which is what `respondError` used to log. A poll that only says `running` is not logged (`isJobPoll`, the same mechanism as the healthcheck's quiet probe); the finishing poll, a 404 and any auth failure are.
- **The job ID never reaches a log in full.** `shortJobID` (prefix plus 8 hex) everywhere, including the request path on the `→`/`←` lines and in `respondError`'s line (`logPath`). Found by the test, not by reading: the first version logged the full ID through the URL path.
- **Flights use the Server's clock** (`Server.Clock`, tests only), so expiry is tested with a fake clock instead of sleeps.

**How "same body as before" was proven.** Golden bodies were captured from the synchronous handler *before* the change (`internal/api/testdata/golden/`, four scenarios including HTML-escaped MDL and two error statuses), and `TestJobs_ResultMatchesTheOldSyncBody` holds the async result to them. For real: an async extraction of `13677c2 → c340a97` against the container gives a `result` byte-identical to the Phase 1 synchronous capture (10,433 bytes, `requestId` normalised). The test helper `h.post` is now POST + poll, so every older extract test runs through the async path too; the three guarded integration tests pass that way against the real repo.

**Real captures** for the Mendix side: `testdata/contract/`.

---

## 10. Admin read endpoints (stage 9 Phase 4, 2026-12-06)

Spec: `MERA-stage9.md` Phase 4. Code: `internal/api/adminstatus.go`, `adminjobs.go`, `adminlogs.go`; every route needs the admin key.

**The file-name rule is logrotate's own, run backwards.** `logrotate.Writer.Owns(name)` parses a candidate into a date and an iterator and accepts it only if `nameFor` renders exactly the same string back. So the allow-list is the naming rule itself, not a regex that could drift from it, and anything non-canonical fails: separators, `..`, `+1` or `01` iterators (which `strconv.Atoi` alone would accept), impossible dates. A name is used only after `Owns`, then joined to the log dir; nothing is cleaned or resolved. Mutation-checked: with the check disabled, the traversal test reads the planted secret outside the log dir. Live: `../../../proc/self/environ` in every shape the spec lists gives 400; a `%2e%2e` path segment is cleaned by the mux and never reaches a handler.

**Choices the spec left open:**
- **`lines`:** default 500. Not a whole number, or below 1 → 400. Above 5000 → clamped to 5000. Asking for "a lot" has an obvious meaning; zero or a negative count has none.
- **Filters:** `rid` must look like a request ID (`sanitizeRID`) and matches the logged token `rid=<id> ` exactly (with the space, so `abc` does not match `abcdef`). `contains` is a plain substring, at most 200 bytes. With a filter, `lines` counts matching lines.
- **`truncated`** means the read stopped at `lines` before reaching the start of the file.
- **An incomplete last line is returned**: it is a record still being written, the newest thing in the log.
- **The tail reads backwards in 64 KB chunks**, so a 10 MB file costs a few reads for an unfiltered tail. A filter that matches nothing scans the file once, still chunked (11 ms for the real 33 KB file).
- **No file logging** (`MERA_LOG_FILE` unset): the three log routes answer 404, and status leaves out `disk.logs`.
- **`/admin/status`:** `mxcli.installed` is just the active version until Phase 5 puts mxcli on a volume; `jobs.extractQueued` is always 0 (there is no queue, past `MERA_MAX_JOBS` a POST gets 429); `disk.work.path` is this instance's workspace dir under `/work`. The `/opt/mx` walk is cached 60 s, as specified.
- **`extractor.version`** comes from `-ldflags -X main.version=$GIT_SHA` (Dockerfile build arg, passed by compose; `.git` is not in the build context), and for a local `go build` from Go's own VCS stamp. Build with `GIT_SHA=$(git rev-parse --short HEAD) docker compose up -d --build`, or it reads `unknown`.
- **Admin job store** keeps the last 50, but never drops a queued or running job to make room. Phase 4 has no producers, so `adminJobStore.add` shows in deadcode until Phase 5 uses it.

**Redaction check:** `TestAdmin_LogsNeverHoldThePATOrTheKey` runs a full async `/extract`, succeeding and failing, with a recognisable PAT in the body and in the repo URL, plus the service key and a mistyped key, and asserts no 12-byte window of any of them reaches the log. It passed without changes to any log call site.

---

## 11. Versions on volumes (stage 9 Phase 5, 2026-12-06)

Spec: `MERA-stage9.md` Phase 5. Code: `internal/versions` (disk layout, the installer, mxcli downloads, the startup sweep), `internal/api/adminversions.go` (endpoints, seeding), `adminjobs.go` (the worker), `leases.go`.

**Shape.** `internal/versions` knows the disk and the tools and nothing about HTTP; `internal/api` owns the job queue, the leases and the rules for when an operation is allowed. Every install builds under a dot-name (`/opt/mx/.staging-<v>-<n>`, `/opt/mxcli/.staging-<tag>-<n>`), checks it, then `os.Rename`s it into place. A dot-name is invisible to `mx.ListVersions` and to the mxcli listing by construction (locked in by `TestListVersions_IgnoresStagingAndTrash`), so nothing needs a lock between installer and resolver. Removal is the mirror: rename to `.trash-<v>-<ts>` (instantly invisible), delete in a job. The startup sweep (`versions.Sweep`, before seeding, before serving) removes dot-names and the fetch scratch, so a crash leaves nothing that survives a restart.

**Jobs.** One worker goroutine, FIFO, started on first use; `enqueueAdmin` checks for a queued or running job with a conflicting kind and the same target and adds in one locked step (two identical POSTs cannot both pass). Each job line goes to the job's `logTail` (last 200) and the main log as `admin job=adm_… | <line>`. curl's `--progress-bar` redraws (`\r`-separated, including its opening `#=#=#`, which slipped past the first filter in the first container run) are dropped, or a 1.6 GB download would push everything else out of the tail.

**Leases.** `/extract` takes a lease on the bootstrap version (`mx.Highest`, used by `PrepareMpr`) and on the head's version (if different) and holds both to the end of the run, so `inUse` counts runs. `DELETE` checks the count and renames under the same mutex, then marks the version *gone*: a run that picked it with `Highest` a moment before is refused with a 503 (retry) rather than exec'ing a path that is being renamed away. Reinstalling clears the mark.

**Decisions and corrections:**
- **Smoke test, corrected.** The spec said the staged mx "must start and exit 0". Real `mx --help` exits **1**, as do `diff --help` and `--version`, on all seven versions, checked in the container. `versions.Smoke` accepts exit 0 or 1 (never a signal), rejects fetch-mx.sh's two crash signatures, and requires `--help` to list a `diff` command, which all seven do. Tested: a fake mx that exits 2, is killed, lacks `diff`, or prints "Unhandled exception" fails it.
- **`IsVersionLike`, corrected.** The spec said to reuse it as the validator for `POST /admin/versions`. It checked only the first two segments, so `11.13.0/../../etc` passed: harmless for directory entry names, a path traversal for a request body. Now every character must be `[0-9A-Za-z.-]`, max 64. Reused, not duplicated.
- **`.mera.json` is written before the rename**, not after as the spec lists it, so a version appears with its metadata in one atomic step. Versions without one (copied from an older image) report `validation: "none"`, `installedAt: null`, and a size from one walk per process.
- **503 and 507 bodies are not masked** (`publicErrorMessage`): they are this service's own text about its own state (low disk, removed version, full queue) and useless as "internal error". Every other 5xx is still masked.
- **Low space is checked twice**: at `POST` (507) and again when the queued job starts, which may be much later.
- **`POST /admin/mxcli/activate` is synchronous** (one rename) and refused with 409 while any extraction runs: not for safety (the swap is atomic) but so one extraction's output never comes from two mxcli builds. `DELETE /admin/mxcli/{v}` is synchronous too (one directory).
- **mxcli downloads** use the GitHub releases API; each asset carries a GitHub-computed `digest: sha256:…`, which is verified, and the SHA-256 is logged either way. Installing a tag that is already there (what "install latest" means when it is) is a successful no-op.
- **Seeding** queues mxcli first (when `/opt/mxcli` has none: install and activate), then one install per `mx-versions.txt` line when `/opt/mx` has none. If mxcli builds exist but none is active (killed between install and activate), the newest is activated with no download.
- **Configuration.** `MERA_MXCLI_ROOT` (`/opt/mxcli`), `MERA_MXCLI_BIN` (default `<root>/current/mxcli`), `MERA_FETCH_MX`, `MERA_MX_SEED_FILE`, `MX_FETCH_SCRATCH` (`/work/.mx-fetch-scratch`), `MERA_MX_INSTALL_TIMEOUT` (30m), `MXCLI_VERSION` (seed, `latest`). The image sets the paths; `.env` sets host paths for `go run .`.
- **Timeouts kill the tree.** fetch-mx.sh is bash running curl and tar; commands run in their own process group (as gitops does for git). Mutation-checked: without it, the timeout test finds the fake script's child still alive.
