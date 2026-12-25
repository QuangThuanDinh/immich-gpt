# AGENTS.md

## Overview

immich-gpt has a Go backend and a React/TypeScript frontend. It connects to
external Immich, AI and OIDC services. Production is one Go process with SQLite,
in-process background jobs and the scheduler. No Python, Node.js or Redis runs
in production; Node/Vite is used only for frontend builds and development.

## Development

Run the backend from `backend/` so `.env` and relative database paths resolve:

```sh
cd backend
go run ./cmd/immich-gpt
```

The API listens on port 8000. Start Vite separately for frontend development:

```sh
cd frontend
npm run dev -- --host 0.0.0.0
```

Vite listens on port 3000 and proxies `/api` to port 8000.

## Checks

```sh
cd backend
go test ./...
go vet ./...
go test -race ./...
```

Race detection requires a supported C toolchain. The production executable is
built with `CGO_ENABLED=0` and does not require one.

```sh
cd frontend
npm run lint
npx tsc --noEmit
npm test
npm run build
```

Frontend assets are written to `backend/static/`, served by Go in production.

## Storage and lifecycle

- Native Go migrations run on startup. Preserve existing SQLite data and secrets.
- A missing `SECRET_KEY` is generated and persisted beside the database.
  Keep `.secret_key` with database backups.
- Run jobs through the bounded in-process worker pool. `WORKER_CONCURRENCY`
  limits concurrent jobs; per-user processing concurrency limits AI requests.
- Stop timers, goroutines, HTTP bodies and database resources on cancellation
  and shutdown. Do not retain full-library metadata or unbounded job logs.
- Keep existing API contracts, per-user isolation and review-first write-back.
- OIDC login requires the existing external identity provider. No password
  fallback or embedded service is permitted.
- Do not add services, downloads, dependencies or alternate execution paths
  without explicit user approval.

## Packaging

`docker build -f Dockerfile.unraid -t immich-gpt .` uses separate Node and Go
build stages and an Alpine runtime with the executable, assets and certificates.
`build.sh` supports the legacy Docker builder using `Dockerfile.unraid.local`.
See `README.md` and `DOCKER.md` for configuration and deployment details.
