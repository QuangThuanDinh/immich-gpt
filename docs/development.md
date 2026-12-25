# Development Guide

## Prerequisites

- Go 1.26 or newer
- Node.js 22 or newer and npm, for React/Vite builds and frontend development only
- Docker, if building a container image

Python and Redis are not used. External Immich, AI and OIDC services are needed
for manual integration testing, not for the automated Go tests.

## Repository layout

- `backend/cmd/immich-gpt/` - executable and graceful shutdown
- `backend/internal/app/` - API, storage, authentication and in-process jobs
- `frontend/` - React/TypeScript UI
- `docker-compose.yml` - single-container production deployment

## Backend

Run from `backend/` so `.env` and relative SQLite paths resolve correctly:

```sh
cd backend
go run ./cmd/immich-gpt
```

The default address is `:8000`; `LISTEN_ADDRESS` overrides it. The default
database is `sqlite:///./data/immich_gpt.db`. Go applies migrations at startup.
A missing `SECRET_KEY` is generated and persisted beside the database in
`.secret_key`; keep this file with database backups. Existing environment
settings are still supported. Configure OIDC before trying to sign in.

Build the executable without a C toolchain:

```sh
cd backend
CGO_ENABLED=0 go build -trimpath -o immich-gpt ./cmd/immich-gpt
```

On PowerShell, set `$env:CGO_ENABLED = "0"` before `go build`.

## Frontend

```sh
cd frontend
npm ci --legacy-peer-deps
npm run dev -- --host 0.0.0.0
```

Vite runs on port `3000` and proxies `/api` to `localhost:8000`. Production
uses compiled static files, not a Node server:

```sh
cd frontend
npm run build
```

The output is `backend/static/`. Go serves it from the same origin as the API.
`STATIC_DIR` can override the static-files directory.

## Quality checks

```sh
cd backend
go test ./...
go vet ./...
go test -race ./...
```

Race detection needs a supported C toolchain, unlike the production build.
Use Linux CI if the local platform lacks that toolchain.

```sh
cd frontend
npm run lint
npx tsc --noEmit
npm test
npm run build
```

## Runtime lifecycle and memory

`WORKER_CONCURRENCY` limits concurrent background jobs. Per-user processing
concurrency controls AI requests within a job. The scheduler runs in-process,
not as another service. Terminating the executable cancels background work,
stops scheduling and shuts down HTTP.

For a memory comparison, measure the same container metric before and after
upgrade, both immediately after startup and after repeated sync/routing runs.
Record peak memory as well as warm-idle memory. A finite test run can identify
retained resources and unbounded growth, but cannot guarantee the absence of
every possible leak.
