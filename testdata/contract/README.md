# Contract captures

Real responses from the running extractor, captured 2026-12-06 (stage 9
Phase 3) against the 11.13.0 test app, pair `13677c2 → c340a97`. The MERA
side builds its JSON structures and import mappings from these, not from the
table in `MERA-stage9.md` §8. Re-capture when a response shape changes.

| File | Call |
|---|---|
| `extract-post-202.json` | `POST /extract` → 202 |
| `extract-poll-running.json` | `GET /extract/{jobId}` while running |
| `extract-poll-succeeded.json` | … finished; `result` is the old synchronous 200 body, byte for byte |
| `extract-poll-failed.json` | … failed: a repo that does not exist, so the old `502` |
| `extract-poll-404.json` | unknown or expired job |
| `admin-status.json` | `GET /admin/status` (stage 9 Phase 4) |
| `admin-jobs.json` | `GET /admin/jobs`: empty until Phase 5 adds admin jobs |
| `admin-job-404.json` | `GET /admin/jobs/{id}`, unknown id |
| `admin-logs.json` | `GET /admin/logs?lines=3&file=…` |
| `admin-logs-400.json` | `GET /admin/logs?lines=0` |
| `admin-logs-files.json` | `GET /admin/logs/files` |
| `admin-versions.json` | `GET /admin/versions` (stage 9 Phase 5): seven seeded, 11.10.0 reinstalled, 11.16.0 added |
| `admin-versions-post-202.json` | `POST /admin/versions {"version":"11.16.0"}` |
| `admin-job-running.json` | that install, 3 s in |
| `admin-job-mx-install.json` | that install, finished (`logTail` is the last 200 lines) |
| `admin-job-mx-remove.json` | `DELETE /admin/versions/11.10.0`'s job |
| `admin-mxcli.json` | `GET /admin/mxcli` |
| `admin-mxcli-activate.json` | `POST /admin/mxcli/activate` |
| `admin-mxcli-delete-active-409.json` | `DELETE /admin/mxcli/{active}` |

The job IDs inside expired long ago and unlock nothing. Not captured yet:
`429` (needs `MERA_MAX_JOBS` runs at once), `507` from `POST /admin/versions`
(needs a disk below `MERA_MIN_FREE_BYTES`; covered by a unit test), and `GET /admin/logs/files/{name}`, which is the file itself as
`text/plain` with `Content-Disposition: attachment`. Note `extract-poll-failed.json`
carries `"internal error"` for a 502: see design notes §7 item 9 before
building error handling on that text.
