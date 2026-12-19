# calmirror

`calmirror` is a standalone, single-binary Go daemon and web admin UI for **one-way CalDAV calendar mirroring**.

Mirror events from a work calendar (for example, Yandex Calendar) into a shared personal or family calendar (for example, Apple iCloud) while stripping attendees, organizers, and sensitive details — so mirrored events never trigger external invitations or leak meeting descriptions.

## Why it is safe

- **Deterministic copy identity (`cm-...`):** every mirrored copy has a stable object name and UID derived from its rule and source event, so restarts or lost `state.json` do not create duplicates.
- **Scheduling guard:** refuses to overwrite or delete events that carry `ATTENDEE` or `ORGANIZER` properties (preventing accidental cancellation spam).
- **Deletion budget & explicit confirmation:** large or unexpected deletions are held back until you review the server-computed candidate list and confirm it in the web UI.
- **Dry-run & rollback snapshots:** preview rule runs without writing anything, and download a merged `.ics` snapshot of a rule's target copies at any time.
- **Zero database:** stores everything as atomic JSON/YAML files (`config.yaml`, `accounts.json`, `state.json`, `status.json`).
- **Secure by default:** loopback listeners need no auth; binding beyond loopback automatically enforces HTTP Basic Auth (with a randomly generated one-time password on first start) and signed SameSite CSRF protection on every form POST.

## Quick start (Docker Compose)

1. Download [`docker-compose.yml`](docker-compose.yml) and create host directories owned by uid/gid `10001`:

```bash
mkdir -p ./data ./config
sudo chown -R 10001:10001 ./data ./config
```

2. Start the container:

```bash
docker compose up -d
```

3. Read the generated admin credentials (printed once on first start and saved in `./data/ui.pass`):

```bash
docker compose logs calmirror
```

4. Open `http://127.0.0.1:8088`, sign in with username `admin` and the printed password, add your CalDAV accounts (using app-specific passwords), and create a mirror rule.

## Standalone binary

Prebuilt static binaries (`linux/amd64`, `linux/arm64`, `darwin/arm64`) with SHA-256 checksums are published on the [GitHub Releases](https://github.com/marriva/calmirror/releases) page, or build directly with Go 1.26+:

```bash
go install github.com/marriva/calmirror/cmd/calmirror@latest
```

Run against local directories:

```bash
calmirror --config ./config/config.yaml --init
calmirror --config ./config/config.yaml
```

## Configuration

On first start, `calmirror` creates `config.yaml` and a random `ui.pass` in the data directory. See [`config.example.yaml`](config.example.yaml) for a full template (unknown keys are rejected):

```yaml
listen: 127.0.0.1:8088
data_dir: /var/lib/calmirror
log_lines: 500
default_interval: 10m
timezone: UTC
auth:
  user: admin
  password_file: /var/lib/calmirror/ui.pass
notify:
  webhook_url: ""
  heartbeat_url: ""
  after_failures: 3
  heartbeat_grace: 45m
```

- `listen` — HTTP address for the web UI and health endpoints (default `127.0.0.1:8088`). Override at runtime with the `CALMIRROR_LISTEN` environment variable (useful in containers without editing `config.yaml`).
- `data_dir` — directory for `accounts.json`, `state.json`, `status.json`, and `ui.pass` (default `/var/lib/calmirror`).
- `log_lines` — in-memory ring buffer size for `/logs` (default `500`).
- `default_interval` — fallback sync interval in Go duration format (default `10m`, e.g. `15m`, `1h`).
- `timezone` — IANA timezone for floating dates and the UI (default `UTC`; e.g. `Europe/Moscow`, `America/New_York`, embedded via `time/tzdata`).
- `auth.user` / `auth.password_file` — Basic Auth credentials when listening outside loopback.
- `notify.webhook_url` — optional webhook for consecutive failures, recovery, guard-blocked deletions, and repaired target copies.
- `notify.heartbeat_url` — optional deadman-switch URL pinged after healthy runs.
- `notify.after_failures` / `notify.heartbeat_grace` — alert threshold and deadman grace duration (defaults `3` and `45m`).

Endpoints requiring no auth (for healthchecks and probes): `GET /livez` and `GET /healthz`.

## CLI flags

Matches `calmirror --help`:

| Flag | Description |
| --- | --- |
| `-config string` | Path to the YAML configuration file (default `/etc/calmirror/config.yaml`) |
| `-init` | Create the data directory, a config file, and an admin password, then exit |
| `-once` | Run every enabled rule once, print a summary, and exit |
| `-dry-run` | With `--once`, report what would happen and write nothing |
| `-purge-rule string` | Remove one rule from `accounts.json` and exit (does not delete calendar copies) |
| `-backup string` | Write one `.tar.gz` archive of `config.yaml`, `ui.pass`, `accounts.json`, `state.json`, and `status.json`, then exit |
| `-restore string` | Restore the files of an archive written by `--backup`, then exit |

> Offline commands (`--backup`, `--restore`, `--purge-rule`) take an exclusive lock on the data directory — stop the daemon before running them.

## Deployment notes

- **Raspberry Pi / ARM64:** place `CALMIRROR_DATA_DIR` on an SSD rather than an SD card if possible, because `state.json` is rewritten atomically on sync runs.
- **Transparent DNS proxies (e.g. Clash/mihomo fake-IP):** if Docker bridge networking cannot resolve CalDAV domains, switch `ports:` to `network_mode: host` in `docker-compose.yml`.
- **Reverse proxy / TLS:** keep `ports: ["127.0.0.1:8088:8088"]` and terminate TLS in front of calmirror (Caddy, nginx, Traefik).
- **Supervision:** calmirror intentionally exits when an enabled rule makes no progress for three consecutive intervals so Docker (`restart: unless-stopped`) or systemd can restart it cleanly.

## Tested providers & limitations

- **One-way mirror only.** Edits made to mirrored copies in the target calendar are overwritten on the next run (with a notification).
- **Tested against:** Yandex CalDAV and Apple iCloud CalDAV (including shard redirects that require replaying `Authorization`).
- **App-specific passwords required:** regular account passwords do not work for iCloud or Yandex CalDAV.

## License

[MIT](LICENSE)
