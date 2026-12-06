# CLAUDE.md — MERA project

## Where to start

Read `MERA-session-status.md` first — it's the living "where are we, what's next" doc, meant to be updated at the end of each work session. The other docs it points into:
 
| Doc | What it's for |
|---|---|
| `MERA-redesign-architecture.md` | The design spine (rev 2). All six decisions, all five agent definitions, the finding schema, the domain model, phasing. **§2 is required reading** before touching Stage 8 — it defines `mx diff` vs `mxcli` and the `ChangeUnit` contract. |
| `MERA-implementation-manual.md` | The build guide. **§1.3** (mx version matrix + Dockerfile), **§1.4** (the frozen `/extract` REST contract), **§1.5** (the 14-step extraction algorithm) are what Stage 8 is built from. Parts 2–9 are the entire, still-unbuilt Mendix side. |
| `MERA-stage{X}.md` | The active build document — X for the current working stage.  Will be dynamically updated. Read before session. When multiple stage documents exists, request Jord to remove the oldest (lowest stage) |
| `MERA-extractor-design-notes.md` | Why the extractor's Go code is shaped the way it is. Package split, the concurrency story, mxcli gotchas, open items. No source listings — the repo is the source of truth for code. |

## House rules carried over from these docs — keep following them

- **Don't check off a checklist "Build" item until its matching "Verify" item has actually passed against real output.** This is the checklist's own stated rule (see its header) — it's there on purpose, not an oversight to fix.
- **Prefer real captured output over guessed fixtures.** `mxcli` and `mx` are both alpha-ish or version-sensitive tools with surprising real-world behavior — see `MERA-session-status.md` for several examples that would have been easy to get wrong by reasoning alone: the UTF-8 BOM on `mx`'s JSON output, the `App.mpr`/`MERA.mpr` self-reference mismatch, `dump-mpr`'s own exit-code table being different from `diff`'s. If a fixture isn't real captured output yet, say so explicitly rather than presenting it as validated.
- **When something in the docs turns out to be wrong once tested for real, don't silently fix it — log the correction.** See `MERA-session-status.md`'s narrative style and `MERA-implementation-manual.md`'s "Correction, logged ..." notes for the pattern. A false assumption someone acted on is worth leaving a visible trace of, not quietly erasing.
- **Degrade, don't fail.** A recurring design rule across these docs (per-unit describe failures, tool budget exhaustion, MCP tool failures, a down BP server) is: one bad piece should produce a warning and let the rest of the result ship, never take down the whole request. Hold new code to the same standard by default.