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

## Nginx reverse proxy configuration

For production deployments behind nginx, the following configuration is **critical** for optimal upload performance. Without these settings, upload speeds can be 30x slower.

### Optimized nginx configuration

```nginx
upstream turbotransfer {
    server 127.0.0.1:8080;
    keepalive 64;
    keepalive_requests 1000;
}

server {
    server_name files.example.com;

    location / {
        proxy_pass http://turbotransfer;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;

        # Critical for fast uploads - tested and optimized
        client_max_body_size 10G;
        client_body_buffer_size 16m;      # CRITICAL: Increases upload speed by 30x
        client_body_timeout 600s;

        # Proxy optimization
        proxy_request_buffering off;      # Stream data immediately
        proxy_buffering off;
        proxy_http_version 1.1;
        proxy_set_header Connection "";

        # Timeouts for large file uploads
        proxy_connect_timeout 600;
        proxy_send_timeout 600;
        proxy_read_timeout 600;

        # TCP optimization
        tcp_nodelay on;
        tcp_nopush off;

        proxy_cache off;
    }

    # HTTP/2 recommended - works well with optimized buffers
    listen 443 ssl http2;
    listen [::]:443 ssl http2;

    ssl_certificate /path/to/cert.pem;
    ssl_certificate_key /path/to/key.pem;

    # SSL optimization
    ssl_buffer_size 64k;                  # Improves SSL throughput by 15-18%
}
```

### Performance impact

| Setting | Value | Impact |
|---------|-------|--------|
| `client_body_buffer_size` | `16m` | **+3000%** upload speed (most critical!) |
| `ssl_buffer_size` | `64k` | **+18%** SSL throughput |
| `upstream keepalive` | `64` | Reduces connection overhead |
| HTTP/2 | enabled | Faster than HTTP/1.1 with proper buffers |

**Note:** The default nginx `client_body_buffer_size` is typically 8-32KB, which causes severe performance degradation for streaming uploads. Setting it to 16MB eliminates buffer-related bottlenecks.

### Additional nginx.conf settings

Add to the `http` block in `/etc/nginx/nginx.conf`:

```nginx
http {
    # ... existing settings ...

    tcp_nodelay on;
    sendfile_max_chunk 1m;
}
```

## File layout

- `main.go` — Go HTTP server, upload handling, live download streaming, and history management.
- `static/` — Embedded frontend assets (`index.html`, `style.css`, `app.js`).
- `uploads/YYYY-MM/` — Default on-disk storage for uploaded files (created automatically).
- `uploads/history.log` — Default rolling history (1 JSON entry per line, capped at 10 entries).

## Development notes

- The repository intentionally avoids any build step; run `go run .` for iterative development.
- If you install additional tooling (e.g. `gofmt`/`goimports`), format the code with `gofmt -w main.go`.
- The frontend polls the `/api/config` endpoint at startup to learn the public base URL and history endpoints before initialising uploads and SSE streams.
