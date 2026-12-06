# mera-extractor
Uses `mxcli` alpha project by `Mendix Labs` and actual Mendix binaries to extract changes and analyze them

# Mendix versions and mxcli
The Mendix toolsets (`mx`) and `mxcli` live on Docker volumes (`mera-mx`,
`mera-mxcli`), not in the image. On a fresh volume the extractor installs mxcli
and every version in `mx-versions.txt` (the seed list) at startup, one job at a
time; that takes a few minutes per version. After that, manage them with the
admin key:

```bash
A="Authorization: Bearer $(cat secrets/mera_admin_key)"
curl -H "$A" localhost:8081/admin/versions                         # installed mx versions
curl -H "$A" -d '{"version":"11.16.0"}' localhost:8081/admin/versions   # install one (a job)
curl -H "$A" -X DELETE localhost:8081/admin/versions/11.10.0        # remove one
curl -H "$A" localhost:8081/admin/jobs                             # job progress and logs
curl -H "$A" localhost:8081/admin/mxcli                            # active and installed mxcli
curl -H "$A" -d '{"version":"latest"}' localhost:8081/admin/mxcli       # install (not activate)
curl -H "$A" -d '{"version":"v0.36.0"}' localhost:8081/admin/mxcli/activate
```

Installs run `scripts/fetch-mx.sh add-trimmed-version`, which downloads and trims
the real Mendix release. A new version is marked `"validation":"smoke"` (mx
starts); mark it `"diff"` only after a real extraction on that version checked
out: `POST /admin/versions/{v}/validation {"validation":"diff"}`. Details:
`.ai-context/MERA-stage9.md` Phase 5.

# known issues
- Works for diff on the same Mendix version. Only a small subset of Mendix version is supported (see mx-versions.txt)
- Diffing and analyzing does not work for version upgrade commits
# Running it locally (Ubuntu on WSL2 → Windows)
All commands run from this folder (`~/mera/extractor`) in the Ubuntu shell.
`docker-compose.yml` publishes container port `8080` on host port **`8081`**
(8080/8090 are taken by Studio Pro), and WSL2 forwards `localhost` to Windows,
so the Mendix app on Windows reaches it at **http://localhost:8081**.

```bash
# start Docker if it isn't running yet (Docker Engine inside WSL)
sudo service docker start

# once: create the two API keys (secrets/, git-ignored). Without them the
# container refuses to start.
scripts/new-api-keys.sh

# build (if needed) and start in the background
docker compose up -d --build     # drop --build to reuse the existing image

# check it's up — from Ubuntu, or from a browser/PowerShell on Windows
curl http://localhost:8081/health                  # {"status":"ok"} only
curl -H "Authorization: Bearer $(cat secrets/mera_api_key)" http://localhost:8081/health   # full body
```

Every endpoint except a keyless `GET /health` needs `Authorization: Bearer <key>`:
the service key (`secrets/mera_api_key`) for `POST /extract`, the admin key
(`secrets/mera_admin_key`) for `/admin/*`. MERA needs the service key. For a
local run without keys set `MERA_AUTH_DISABLED=true`, never on a machine
reachable from outside. Details: `.ai-context/MERA-stage9.md` Phase 2.

Day-to-day:

```bash
docker compose ps                # status
docker compose logs -f           # follow container output (also ./logs/extractor.log)
docker compose restart           # restart without rebuilding
docker compose down              # stop and remove the container
docker compose down -v           # ...and drop the volumes: clones, AND the installed
                                 # versions (the next start downloads them again)
```

Debug build (delve on `127.0.0.1:2345`; process waits until the IDE attaches and continues):

```bash
docker compose -f docker-compose.yml -f docker-compose.debug.yml up --build
```

If Windows can't reach `localhost:8081`, check that WSL localhost forwarding is
on (it is by default; `localhostForwarding=true` in `%UserProfile%\.wslconfig`),
or use the WSL IP from `hostname -I` instead.
