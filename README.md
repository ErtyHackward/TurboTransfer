# TurboTransfer

TurboTransfer is a lightweight Go service for streaming file uploads and instant sharing. As soon as an upload begins, the uploader receives a short, shareable link; other clients can start downloading immediately, even while the upload is still in progress.

## Features

- Go backend with zero external dependencies or database requirements.
- Direct download URLs mirror the on-disk storage layout (e.g. `/files/2025-10/my_video_2.mp4`), with automatic sanitising and numeric suffixes to avoid collisions.
- Parallel uploads from a single browser session are supported: the most recent transfer stays in the main progress panel while earlier ones stream in the shared history feed.
- Real-time progress updates for the uploader and instant download access for recipients.
- Global upload history (last 10 files) stored in a plain text log and delivered to browsers via Server-Sent Events — new uploads appear instantly and stay highlighted until they finish.
- Pluggable storage root that organises uploaded files into `YYYY-MM/` subdirectories.
- Optional external base URL configuration for reverse-proxy deployments.
- Disk-space awareness: the UI warns when the storage volume drops below 10% free to avoid failed uploads.

## Prerequisites

- Go 1.21 or newer.

## Quick start

```bash
go run .
```

The server listens on port `8080` by default. Open <http://localhost:8080> and drag any file into the page to start uploading. A short download URL appears immediately; open it in another browser tab/window to watch the download stream in real time.

## Configuration

All configuration is handled via environment variables.

| Variable | Default | Description |
|----------|---------|-------------|
| `PORT` | `8080` | TCP port to bind. |
| `PUBLIC_BASE_URL` | derived from the request | Override the base URL used when generating download links (set this when running behind a reverse proxy, for example `https://files.example.com`). |
| `STORAGE_ROOT` | `uploads` | Root directory for uploads; files are saved under `STORAGE_ROOT/YYYY-MM/`. |
| `HISTORY_LOG_PATH` | `<STORAGE_ROOT>/history.log` | Path of the plain-text history log (JSON lines). |

Filenames are sanitised server-side. If an upload would overwrite an existing file in the target month directory, the service appends a numeric suffix (`_2`, `_3`, …) to keep every stored file unique.

The frontend polls `/api/disk` every 30 seconds (and on page load) to render a warning banner when the backing storage volume falls below 10% free space.

Example for a reverse-proxy setup that stores files under `/var/data/turbo`:

```bash
export PORT=8090
export PUBLIC_BASE_URL="https://files.example.com"
export STORAGE_ROOT="/var/data/turbo"
go run .
```

The history API and Server-Sent Events feed stream the last 10 uploads from the log file, so every connected browser sees updates (including in-progress transfers) as soon as a new upload begins or finishes.

## File layout

- `main.go` — Go HTTP server, upload handling, live download streaming, and history management.
- `static/` — Embedded frontend assets (`index.html`, `style.css`, `app.js`).
- `uploads/YYYY-MM/` — Default on-disk storage for uploaded files (created automatically).
- `uploads/history.log` — Default rolling history (1 JSON entry per line, capped at 10 entries).

## Development notes

- The repository intentionally avoids any build step; run `go run .` for iterative development.
- If you install additional tooling (e.g. `gofmt`/`goimports`), format the code with `gofmt -w main.go`.
- The frontend polls the `/api/config` endpoint at startup to learn the public base URL and history endpoints before initialising uploads and SSE streams.
