# Docker Deployment Guide

Immich GPT ships as a **single Docker image**. The Go executable serves the API,
React assets, background jobs, and scheduler. Python, Node.js, Redis, and RQ are
not present in production. Node/Vite and the Go compiler run only in build stages.

---

## Single-container (recommended)

One image, one container, zero extra services.

### Unraid Community Apps

Search for **Immich GPT** in the CA plugin.  The template pre-fills all required fields.

### Manual Docker run

```bash
docker run -d \
  --name immich-gpt \
  --restart unless-stopped \
  -p 8000:8000 \
  -v /path/to/appdata/immich-gpt:/data \
  -e IMMICH_URL=http://192.168.1.x:2283 \
  -e IMMICH_API_KEY=your-key \
  -e OPENAI_API_KEY=sk-... \
  -e OIDC_ISSUER=https://identity.example.com/realms/private \
  -e OIDC_CLIENT_ID=immich-gpt \
  -e OIDC_CLIENT_SECRET=YOUR_CLIENT_SECRET \
  -e OIDC_REDIRECT_URI=https://photos-ai.example.com/api/auth/oidc/callback \
  ghcr.io/quangthuandinh/immich-gpt:latest
```

### Docker Compose

```bash
cp .env.example .env   # fill in DATA_DIR, IMMICH_URL, IMMICH_API_KEY at minimum
docker compose up -d
```

`DATA_DIR` in `.env` controls where persistent data lives on the host.  For Unraid it defaults to `/mnt/user/appdata/immich-gpt`; change it to any path you prefer.

`docker compose build` now requires Docker Buildx 0.17 or later. On older Unraid or distro-packaged Docker installs, use the published GHCR image with `docker compose up -d`, or build locally with `./build.sh` as shown below.

---

## First login

1. Open `http://your-server:8000` in a browser.
2. Select **Sign in with OIDC**. On an empty database the first OIDC user becomes admin; existing accounts link by exact `preferred_username`, preserving data and roles. Password login is removed.
3. Once logged in, go to **Settings → Immich Connection** to configure your Immich URL and API key if you did not set them via environment variables.
4. Other provider users automatically get normal user accounts. Use **Users** to pre-create roles or disable/delete accounts. No username/email allowlist is applied.

Configure the four `OIDC_` variables shown above and register the exact callback
at your existing provider before login. Use HTTPS except for loopback development.
Back up the database before upgrading; old password sessions are invalidated.
See [OIDC configuration and migration](README.md#oidc-only-authentication-and-existing-accounts).

---

## Background jobs

The bounded Go worker pool runs in the same process as the API. Set
`WORKER_CONCURRENCY` to control concurrent jobs. The scheduler also runs
in-process. No extra ports, services, or credentials are required for workers.
Stopping the container stops the API, workers, and scheduler together.
Redis/RQ distributed workers are no longer supported.

---

## Building the image locally

The production image uses separate Node/Vite and Go build stages, followed by
a small Alpine runtime containing the executable, static assets and CA
certificates. Build-time Go modules and npm packages are downloaded normally;
the running application downloads no tools or runtimes.

```bash
./build.sh
```

The script avoids `docker compose build`, so it still works on older Docker installations that do not ship a new enough Buildx plugin.

---

## Volumes

| Host path (default) | Container path | Purpose |
|---------------------|----------------|---------|
| `DATA_DIR` → `/mnt/user/appdata/immich-gpt` | `/data` | SQLite database (`immich_gpt.db`), settings, job history, user accounts |
| *(optional)* | `/logs` | Rotating log files — mount a host path to persist logs across restarts |

The Compose file uses a **bind-mount** (not a named Docker volume) so the data directory is directly browsable on the host — ideal for Unraid, where `/mnt/user/appdata` is the standard location for container data.

To use a different path, set `DATA_DIR` in your `.env`:

```dotenv
DATA_DIR=/mnt/user/appdata/immich-gpt   # Unraid default
# DATA_DIR=/opt/immich-gpt/data         # Linux example
```

**Back up `DATA_DIR`.**  It contains your routing tree, routing plans, settings, job history, AI output, and user accounts.

---

## Environment variables

| Variable | Default | Description |
|----------|---------|-------------|
| `DATA_DIR` | `/mnt/user/appdata/immich-gpt` | Host path bind-mounted to `/data` (Compose only) |
| `SECRET_KEY` | *(auto-generated)* | Cryptographic key for session cookies — auto-generated on first boot and saved to `/data/.secret_key` |
| `SESSION_COOKIE_SECURE` | `false` | Set `true` when running behind HTTPS |
| `IMMICH_URL` | *(empty)* | Immich server URL — can also be set per-user in the UI |
| `IMMICH_API_KEY` | *(empty)* | Immich API key — can also be set per-user in the UI |
| `OPENAI_API_KEY` | *(empty)* | OpenAI key (optional — configure via UI per user) |
| `OPENAI_MODEL` | `gpt-4o` | Default model when using env-based OpenAI config |
| `TZ` | `UTC` | IANA timezone used for displayed timestamps and job log clocks (for example, `America/Vancouver`) |
| `WORKER_CONCURRENCY` | `2` | Concurrent background jobs in the Go worker pool |
| `ROUTING_PLAN_PAGE_SIZE` | `20` | Photos shown per Routing Plan review page (1–100) |
| `DATABASE_URL` | `sqlite:////data/immich_gpt.db` | SQLite database path |
| `LOG_LEVEL` | `INFO` | Logging verbosity: DEBUG, INFO, WARNING, ERROR |
| `APP_PORT` | `8000` | Host port (Compose only) |
| `IMMICH_GPT_IMAGE` | `ghcr.io/quangthuandinh/immich-gpt:0.7.0` | Image tag used by `docker-compose.yml` |

### Internet-exposed deployments

If you expose Immich GPT to the internet (e.g. through a reverse proxy), set:

```env
SESSION_COOKIE_SECURE=true
```

This marks the session cookie `Secure`, ensuring it is only sent over HTTPS.  See [`docs/reverse-proxy.md`](docs/reverse-proxy.md) for Nginx and Caddy configuration examples.

---

## Upgrading

```bash
docker compose pull && docker compose up -d
```

Native Go migrations run automatically on startup against the existing SQLite
database. Keep the same `/data` mount, `.secret_key`, OIDC configuration and
port mapping. No manual reconfiguration or data conversion is needed for the
single-container upgrade. Back up `/data` before upgrading.

---

## Building the image locally (no GHCR required)

If the GHCR image isn't available yet (e.g. you are deploying before the first CI run completes), build the image directly from source:

```bash
# Build a local image with the same tag used by docker-compose.yml
./build.sh
docker compose up -d
```

Or build a custom local tag and tell Compose to use it:

```bash
./build.sh immich-gpt:local
IMMICH_GPT_IMAGE=immich-gpt:local docker compose up -d
```

---

## Publishing to GHCR (maintainers)

The GitHub Actions workflow (`.github/workflows/docker.yml`) publishes automatically:

| Trigger | Tags pushed |
|---------|-------------|
| Push / merge to `main` | `:latest`, `:main` |
| Version tag `v1.2.3` | `:latest`, `:1.2.3`, `:1.2`, `:1` |
| Manual dispatch | same as whichever ref was selected |

To publish manually:

```bash
docker build -f Dockerfile.unraid -t ghcr.io/quangthuandinh/immich-gpt:latest \
                                   -t ghcr.io/quangthuandinh/immich-gpt:0.7.0 .
docker push ghcr.io/quangthuandinh/immich-gpt:latest
docker push ghcr.io/quangthuandinh/immich-gpt:0.7.0
```
