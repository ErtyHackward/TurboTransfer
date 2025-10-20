# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

TurboTransfer is a lightweight Go service for streaming file uploads with instant sharing. Files can be downloaded while still uploading (live streaming). The service has zero external dependencies and requires no database.

## Development Commands

### Running the Service
```bash
go run .
```
Server listens on port 8080 by default. Access at http://localhost:8080

### Formatting Code
```bash
gofmt -w *.go
```

### Building
```bash
go build -o turbotransfer
```

## Configuration

All configuration via environment variables:
- `PORT` - TCP port (default: 8080)
- `PUBLIC_BASE_URL` - Base URL for download links (for reverse proxy deployments)
- `STORAGE_ROOT` - Root directory for uploads (default: "uploads")
- `HISTORY_LOG_PATH` - Path to history log (default: "<STORAGE_ROOT>/history.log")

## Architecture

### Core Components

**SessionManager** (main.go:513)
- Central coordinator for all upload sessions and file reservations
- Maintains in-memory maps: sessions by ID, sessions by path, and reservations
- Thread-safe with RWMutex
- Handles filename collision resolution with numeric suffixes (_2, _3, etc.)
- Generates unique YouTube-style 11-character IDs for uploads

**UploadSession** (main.go:799)
- Represents an active upload with concurrent read/write support
- Uses sync.Cond for streaming reader coordination
- Writer appends data while multiple readers can download simultaneously
- Tracks upload progress, completion state, and errors

**streamingReader** (main.go:863)
- Implements live download while upload is in progress
- Blocks and waits when catching up to upload position
- Uses ReadAt for concurrent reads from same file
- Wakes up via condition variable when new data arrives

**HistoryStore** (main.go:964)
- Maintains last 10 completed uploads in plain text JSON log
- In-memory entries with disk persistence
- Pub/sub model for real-time updates via Server-Sent Events
- Watchers receive snapshot on subscribe plus updates on changes

### Upload Flow

1. Client POSTs to `/api/uploads/reserve` with filename
2. Server generates unique ID, reserves path with collision handling
3. Client PUTs data to `/upload/{id}?filename=...`
4. SessionManager creates UploadSession, opens file for writing
5. HistoryStore.Begin() broadcasts in-progress entry to SSE subscribers
6. Data streams in, progressWriter updates session size and wakes readers
7. On completion: HistoryStore.Complete() persists entry and broadcasts update

### Download Flow

1. Request `/files/YYYY-MM/filename`
2. Check SessionManager.GetByPath() for active upload session
3. If active: NewReader() returns streamingReader for live download
4. If completed: Serve from disk as normal file
5. streamingReader waits on sync.Cond when reading faster than upload

### Platform-Specific Code

- `disk_usage_unix.go` - Uses syscall.Statfs for Unix/Linux/Mac
- `disk_usage_windows.go` - Uses GetDiskFreeSpaceExW for Windows
- Build tags ensure correct implementation is compiled per platform

### Directory Structure

```
uploads/
  YYYY-MM/          # Files organized by month
    file1.ext
    file2_2.ext     # Collision-resolved filename
  history.log       # JSON lines, last 10 completed uploads
static/
  index.html        # Frontend UI
  style.css
  app.js            # Upload/download/SSE client
```

## Key Patterns

**Concurrent Read/Write**
Files being uploaded can be downloaded simultaneously. The streamingReader uses a condition variable to wait for new data, enabling true streaming before upload completes.

**Filename Safety**
All filenames pass through sanitizeFilename() (main.go:1212) which strips path separators and dangerous characters. uniqueFilenameLocked() ensures no overwrites by appending numeric suffixes.

**Lock Ordering**
SessionManager holds lock briefly during lookups. Individual UploadSession locks are held during state updates. HistoryStore lock protects entries and watchers map. No nested locking between these components.

**ID Generation**
Uses crypto/rand with base64-url-safe alphabet to generate 11-character IDs (main.go:1199). Collision detection via SessionManager maps.

## API Endpoints

- `GET /` - Serve static frontend
- `POST /api/uploads/reserve` - Reserve upload ID and path
- `PUT /upload/{id}?filename=...` - Stream upload data
- `GET /files/{subdir}/{filename}` - Download (live or completed)
- `GET /api/config` - Frontend configuration
- `GET /api/history` - Last 10 uploads snapshot
- `GET /api/history/stream` - SSE stream of upload events
- `GET /api/disk` - Disk space status
- `GET /healthz` - Health check

## Testing Notes

Manual testing workflow:
1. Start server with `go run .`
2. Open browser to http://localhost:8080
3. Drag file into page to test upload
4. Open generated download link in new tab to test streaming download
5. Test concurrent uploads by dragging multiple files
6. Verify history updates in real-time via SSE feed
