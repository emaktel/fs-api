# Development Guide

## Project Overview
FreeSWITCH Call Control API (fs-api) - A Go-based REST API for controlling FreeSWITCH calls via ESL (Event Socket Layer).

## Quick Start Development

1. **Edit code** in `.go` files
2. **Deploy and test** by running: `sudo ./dev-deploy.sh`
3. **Commit when ready** using git

## How It Works

- **Language**: Go, the version `go.mod` names
- **Source files**: `*.go` (main.go, handlers.go, auth.go, middleware.go, types.go, esl.go, utils.go)
- **Build output**: `builds/` folder (git-ignored)
- **Service**: Managed by systemd as `fs-api`
- **Port**: 37274 (configurable via `FSAPI_PORT` env var)
- **ESL Connection**: localhost:8021 (configurable via `ESL_HOST`, `ESL_PORT`, `ESL_PASSWORD`)

## dev-deploy.sh Script

Deploys this checkout on the server it runs on:
1. Vets, tests and builds while the running fs-api keeps serving; the binary is static (`CGO_ENABLED=0`), so it runs on any glibc
2. Keeps the running binary as `/usr/local/bin/fs-api.before-deploy` and installs the new one (`install` replaces a running binary, which `cp` can't)
3. Restarts the service and waits up to 15 s for it to be healthy: active, and `/health` answering healthy with the service's own bearer token (the first `FSAPI_AUTH_TOKENS` entry, read from the unit's `Environment` and every `EnvironmentFile`), or, with no token set, active and listening on 37274
4. Rolls back to the kept binary by itself when it isn't, and exits 1

Run: `sudo ./dev-deploy.sh`

## Testing

After deployment, test with:
```bash
# Health check (with a token from FSAPI_AUTH_TOKENS where tokens are set)
curl -H "Authorization: Bearer $TOKEN" http://localhost:37274/health

# Example: Get FreeSWITCH status
curl http://localhost:37274/v1/status
```

## Key Endpoints

- `POST /v1/calls/{uuid}/hangup` - Hang up a call
- `POST /v1/calls/{uuid}/transfer` - Transfer a call
- `POST /v1/calls/{uuid}/answer` - Answer a call
- `POST /v1/calls/{uuid}/hold` - Put call on hold
- `POST /v1/calls/{uuid}/record` - Start/stop recording
- `POST /v1/calls/{uuid}/dtmf` - Send DTMF digits
- `POST /v1/calls/{uuid}/park` - Park a call
- `POST /v1/calls/bridge` - Bridge two calls
- `POST /v1/calls/originate` - Originate a new call
- `GET /v1/status` - Get FreeSWITCH status
- `GET /health` - Health check

## Logs

View service logs: `journalctl -u fs-api -f`
