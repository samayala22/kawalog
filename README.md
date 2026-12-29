# kawalog

Catalog of CFD grids and cases for `kawa`. A case is one input solved once by one build of `kawa`, with its solution.
Solving the same input again makes a new case.

- `kawalogd` (`server/`): HTTP API backed by PostgreSQL and MEGA S4.
- `kawalog` (`client/`): CLI tool that transfers files to and from S4.

## Build

Static binaries are built into `build/windows/` and `build/linux/`.

### Windows (PowerShell)

```powershell
# Windows (windows/amd64)
$env:CGO_ENABLED = "0"
$env:GOOS = "windows"
$env:GOARCH = "amd64"
go build -o build/windows/kawalog.exe ./client
go build -o build/windows/kawalogd.exe ./server

# Linux (linux/amd64)
$env:CGO_ENABLED = "0"
$env:GOOS = "linux"
$env:GOARCH = "amd64"
go build -o build/linux/kawalog ./client
go build -o build/linux/kawalogd ./server
```

### Linux / macOS (bash)

```bash
# Linux (linux/amd64)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o build/linux/kawalog ./client
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o build/linux/kawalogd ./server

# Windows (windows/amd64)
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -o build/windows/kawalog.exe ./client
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -o build/windows/kawalogd.exe ./server
```

## Server setup (`kawalogd`)

Generate three bearer tokens (`r`, `rw`, `rwd`) and their SHA-256 hashes:

```bash
kawalogd token
```

Set the environment variables for `kawalogd`:

| Variable | Purpose |
|---|---|
| `PGHOST`, `PGPORT`, `PGDATABASE`, `PGUSER`, `PGPASSWORD`, `PGSSLMODE` | PostgreSQL connection (also read by `pg_dump`) |
| `S4_ENDPOINT`, `S4_BUCKET`, `S4_ACCESS_KEY`, `S4_SECRET_KEY` | MEGA S4 bucket and credentials |
| `TOKEN_R_SHA256` | SHA-256 hash of the read-only token (`r`) |
| `TOKEN_RW_SHA256` | SHA-256 hash of the read/write token (`rw`) — use this on remote GPU instances |
| `TOKEN_RWD_SHA256` | SHA-256 hash of the admin token (`rwd`, includes `DELETE`) — keep local |
| `LISTEN` | Listen address (default `127.0.0.1:8090`) |
| `S4_PREFIX` | Optional key prefix (tests only) |

Initialize the database tables once, then start the server:

```bash
kawalogd init
kawalogd serve
```

Run `kawalogd backup` (e.g. from a systemd timer) to upload a `pg_dump --format=custom` snapshot to `backups/` in S4.

## Client setup (`kawalog`)

Create `~/.kawalog/config.json`:

```json
{"server": "https://your-host", "token": "<r, rw, or rwd token>"}
```

Alternatively, pass `--server` / `--token` or set `KAWALOG_SERVER` and `KAWALOG_TOKEN` in the environment (these override `~/.kawalog/config.json`).

Run `kawalog --help` or `kawalog <group> <command> --help` for full command usage. Common commands:

```bash
kawalog grid ls
kawalog grid push grids/<family>/<file>.lb8.ugrid [--bc <file>]
kawalog grid pull <family>/<file>.lb8.ugrid

kawalog case push <folder> -c <campaign> -l "<label>" [--flow-from <id>] [--all]
kawalog case ls [-c <campaign>] [--json]
kawalog case show <id>
kawalog case cat <id> <file>
kawalog case pull <id> [--only history.csv,input.toml] [-o <folder>]
kawalog case unpushed <folder>
kawalog case edit <id> [-c <campaign>] [-l "<label>"]
kawalog case rm <id> [--yes]
```

## Tests

The test suite builds both binaries and runs them against a local Postgres container and the S4 bucket (under a temporary `test/<random>/` prefix, cleaned up on exit).

1. Ensure `../kawa/build/s4.env` exists with `S4_ENDPOINT`, `S4_BUCKET`, `S4_ACCESS_KEY`, and `S4_SECRET_KEY`.
2. Start the disposable Postgres container (with `ca-certificates` for `TestBackup`):

   ```bash
   docker run -d --name kawalog_test -p 127.0.0.1:55432:5432 \
       -e POSTGRES_USER=kawa_test -e POSTGRES_PASSWORD=kawa_test -e POSTGRES_DB=kawa_test postgres:17
   docker exec kawalog_test sh -c "apt-get update && apt-get install -y ca-certificates"
   ```

3. Run the suite:

   ```bash
   go test -v ./tests
   ```
