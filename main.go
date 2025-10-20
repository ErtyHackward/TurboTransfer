package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxBufferSize             = 2 << 20 // 2 MiB chunks to keep throughput high.
	defaultAddr               = ":8080"
	defaultStorageDir         = "uploads"
	defaultHistoryFile        = "history.log"
	clientClosedRequestStatus = 499
	youtubeStyleIDLength      = 11
	idAlphabet                = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
)

var (
	//go:embed static
	embeddedStatic embed.FS

	idPattern     = regexp.MustCompile(fmt.Sprintf(`^[A-Za-z0-9_-]{%d}$`, youtubeStyleIDLength))
	subdirPattern = regexp.MustCompile(`^\d{4}-\d{2}$`)
)

type Config struct {
	Addr           string
	PublicBaseURL  string
	StorageRoot    string
	HistoryLogPath string
}

type DiskUsage struct {
	TotalBytes uint64 `json:"totalBytes"`
	FreeBytes  uint64 `json:"freeBytes"`
}

type DiskStatus struct {
	TotalBytes            uint64  `json:"totalBytes"`
	FreeBytes             uint64  `json:"freeBytes"`
	EffectiveFreeBytes    uint64  `json:"effectiveFreeBytes"`
	InProgressBytes       uint64  `json:"inProgressBytes"`
	FreeFraction          float64 `json:"freeFraction"`
	EffectiveFreeFraction float64 `json:"effectiveFreeFraction"`
}

func loadConfig() Config {
	cfg := Config{
		Addr:           defaultAddr,
		PublicBaseURL:  strings.TrimSuffix(os.Getenv("PUBLIC_BASE_URL"), "/"),
		StorageRoot:    os.Getenv("STORAGE_ROOT"),
		HistoryLogPath: os.Getenv("HISTORY_LOG_PATH"),
	}

	if port := os.Getenv("PORT"); port != "" {
		cfg.Addr = ":" + port
	}

	if cfg.StorageRoot == "" {
		cfg.StorageRoot = defaultStorageDir
	}

	if cfg.HistoryLogPath == "" {
		cfg.HistoryLogPath = filepath.Join(cfg.StorageRoot, defaultHistoryFile)
	}

	return cfg
}

func main() {
	cfg := loadConfig()

	if err := os.MkdirAll(cfg.StorageRoot, 0o755); err != nil {
		log.Fatalf("prepare storage: %v", err)
	}

	if err := os.MkdirAll(filepath.Dir(cfg.HistoryLogPath), 0o755); err != nil {
		log.Fatalf("prepare history dir: %v", err)
	}

	staticContent, err := fs.Sub(embeddedStatic, "static")
	if err != nil {
		log.Fatalf("load static assets: %v", err)
	}

	historyStore, err := NewHistoryStore(cfg.HistoryLogPath)
	if err != nil {
		log.Fatalf("load history: %v", err)
	}

	manager := NewSessionManager(cfg.StorageRoot, historyStore)
	server := &Server{
		manager:    manager,
		static:     http.FS(staticContent),
		history:    historyStore,
		publicBase: cfg.PublicBaseURL,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/uploads/reserve", server.handleReserveUpload)
	mux.HandleFunc("/api/config", server.handleConfig)
	mux.HandleFunc("/api/history", server.handleHistory)
	mux.HandleFunc("/api/history/stream", server.handleHistoryStream)
	mux.HandleFunc("/api/disk", server.handleDisk)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/upload/", server.handleUpload)
	mux.HandleFunc("/files/", server.handleDownload)
	mux.Handle("/", http.FileServer(server.static))

	log.Printf("TurboTransfer listening on %s", cfg.Addr)
	if err := http.ListenAndServe(cfg.Addr, loggingMiddleware(mux)); err != nil {
		log.Fatalf("server error: %v", err)
	}
}

type Server struct {
	manager    *SessionManager
	static     http.FileSystem
	history    *HistoryStore
	publicBase string
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPut:
		// continue
	case http.MethodOptions:
		addCORSHeaders(w)
		w.WriteHeader(http.StatusNoContent)
		return
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	addCORSHeaders(w)

	id := strings.TrimPrefix(r.URL.Path, "/upload/")
	if id == "" || strings.Contains(id, "/") || !idPattern.MatchString(id) {
		http.Error(w, "invalid upload id", http.StatusBadRequest)
		return
	}

	session, err := s.manager.StartUpload(id, strings.TrimSpace(r.URL.Query().Get("filename")))
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ErrSessionExists) {
			status = http.StatusConflict
		} else if errors.Is(err, ErrInvalidFilename) {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	defer r.Body.Close()

	copyBuf := make([]byte, maxBufferSize)
	progress := &progressWriter{session: session}
	bytesCopied, copyErr := io.CopyBuffer(progress, r.Body, copyBuf)

	var finalizeErr error
	switch {
	case copyErr == nil:
		finalizeErr = nil
	case errors.Is(copyErr, context.Canceled) || errors.Is(r.Context().Err(), context.Canceled):
		finalizeErr = context.Canceled
		http.Error(w, "upload cancelled", clientClosedRequestStatus)
	default:
		finalizeErr = copyErr
		http.Error(w, fmt.Sprintf("upload failed: %v", copyErr), http.StatusInternalServerError)
	}

	s.manager.FinalizeUpload(session, finalizeErr)
	if finalizeErr != nil {
		log.Printf("upload %s failed after %d bytes: %v", id, bytesCopied, finalizeErr)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)

	downloadPath := session.downloadPath
	resp := map[string]any{
		"downloadPath":  downloadPath,
		"downloadURL":   s.resolveBaseURL(r) + downloadPath,
		"bytesReceived": bytesCopied,
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	path := strings.TrimPrefix(r.URL.Path, "/files/")
	parts := strings.SplitN(path, "/", 2)
	if len(parts) != 2 {
		http.Error(w, "invalid download path", http.StatusBadRequest)
		return
	}

	subdir, err := url.PathUnescape(parts[0])
	if err != nil || !subdirPattern.MatchString(subdir) {
		http.NotFound(w, r)
		return
	}

	name, err := url.PathUnescape(parts[1])
	if err != nil {
		http.NotFound(w, r)
		return
	}

	if name == "" || strings.Contains(name, "/") || strings.Contains(name, "\\") || name != filepath.Base(name) {
		http.NotFound(w, r)
		return
	}

	relativePath := filepath.Join(subdir, name)

	if session, ok := s.manager.GetByPath(relativePath); ok {
		reader, err := session.NewReader()
		if err != nil {
			http.Error(w, fmt.Sprintf("open file: %v", err), http.StatusInternalServerError)
			return
		}
		defer reader.Close()

		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", buildContentDisposition(session.filename))

		if size, ok := session.SizeIfComplete(); ok {
			w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		}

		buffer := make([]byte, maxBufferSize)
		if _, err := io.CopyBuffer(w, reader, buffer); err != nil {
			log.Printf("download %s interrupted: %v", session.id, err)
		}
		return
	}

	filePath := filepath.Join(s.manager.storageRoot, relativePath)
	file, err := os.Open(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.NotFound(w, r)
		} else {
			http.Error(w, fmt.Sprintf("open file: %v", err), http.StatusInternalServerError)
		}
		return
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		http.Error(w, fmt.Sprintf("stat file: %v", err), http.StatusInternalServerError)
		return
	}
	if info.IsDir() {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", buildContentDisposition(name))
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))

	buffer := make([]byte, maxBufferSize)
	if _, err := io.CopyBuffer(w, file, buffer); err != nil {
		log.Printf("download %s/%s interrupted: %v", subdir, name, err)
	}
}

func (s *Server) handleReserveUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	defer r.Body.Close()
	var req struct {
		Filename string `json:"filename"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	reservation, err := s.manager.ReserveUpload(req.Filename)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ErrInvalidFilename) {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}

	base := s.resolveBaseURL(r)
	resp := map[string]any{
		"uploadID":     reservation.ID,
		"uploadURL":    fmt.Sprintf("/upload/%s", url.PathEscape(reservation.ID)),
		"filename":     reservation.Filename,
		"subdir":       reservation.Subdir,
		"downloadPath": reservation.DownloadPath,
		"downloadURL":  base + reservation.DownloadPath,
	}

	if disk, err := s.diskStatus(); err == nil {
		resp["disk"] = disk
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	config := map[string]any{
		"publicBaseURL":   s.resolveBaseURL(r),
		"downloadPrefix":  "/files/",
		"historyEndpoint": "/api/history",
		"historyStream":   "/api/history/stream",
	}

	if disk, err := s.diskStatus(); err == nil {
		config["disk"] = disk
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(config)
}

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	entries := s.history.List()
	base := s.resolveBaseURL(r)
	payload := s.historyPayload(entries, base)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

func (s *Server) handleDisk(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	disk, err := s.diskStatus()
	if err != nil {
		http.Error(w, fmt.Sprintf("disk stats: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(disk)
}

func (s *Server) handleHistoryStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ctx := r.Context()
	ch := s.history.Subscribe(ctx)
	base := s.resolveBaseURL(r)

	// Send initial snapshot.
	if entries, ok := <-ch; ok {
		payload := s.historyPayload(entries, base)
		writeSSE(w, "history", payload)
		flusher.Flush()
	}

	for {
		select {
		case <-ctx.Done():
			return
		case entries, ok := <-ch:
			if !ok {
				return
			}
			payload := s.historyPayload(entries, base)
			writeSSE(w, "history", payload)
			flusher.Flush()
		}
	}
}

func (s *Server) historyPayload(entries []HistoryEntry, base string) map[string]any {
	payload := map[string]any{
		"history": buildHistoryResponses(entries, base),
	}
	if disk, err := s.diskStatus(); err == nil {
		payload["disk"] = disk
	}
	return payload
}

func (s *Server) resolveBaseURL(r *http.Request) string {
	if s.publicBase != "" {
		return s.publicBase
	}

	proto := "http"
	if forwardedProto := r.Header.Get("X-Forwarded-Proto"); forwardedProto != "" {
		proto = strings.TrimSpace(strings.Split(forwardedProto, ",")[0])
	} else if r.TLS != nil {
		proto = "https"
	}

	host := r.Host
	if forwardedHost := r.Header.Get("X-Forwarded-Host"); forwardedHost != "" {
		host = strings.TrimSpace(strings.Split(forwardedHost, ",")[0])
	}

	return fmt.Sprintf("%s://%s", proto, host)
}

func (s *Server) diskStatus() (*DiskStatus, error) {
	usage, err := getDiskUsage(s.manager.storageRoot)
	if err != nil {
		return nil, err
	}

	inProgress := s.manager.inProgressBytes()
	effectiveFree := usage.FreeBytes
	if inProgress >= effectiveFree {
		effectiveFree = 0
	} else {
		effectiveFree -= inProgress
	}

	status := &DiskStatus{
		TotalBytes:            usage.TotalBytes,
		FreeBytes:             usage.FreeBytes,
		EffectiveFreeBytes:    effectiveFree,
		InProgressBytes:       inProgress,
		FreeFraction:          fraction(usage.FreeBytes, usage.TotalBytes),
		EffectiveFreeFraction: fraction(effectiveFree, usage.TotalBytes),
	}
	return status, nil
}

func addCORSHeaders(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "PUT, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
}

type progressWriter struct {
	session *UploadSession
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.session.writer.Write(b)
	if n > 0 {
		p.session.Advance(int64(n))
	}
	return n, err
}

type SessionManager struct {
	storageRoot string
	history     *HistoryStore

	mu             sync.RWMutex
	sessions       map[string]*UploadSession
	sessionsByPath map[string]*UploadSession
	reservations   map[string]*UploadReservation
	reservedPaths  map[string]*UploadReservation
}

func NewSessionManager(root string, history *HistoryStore) *SessionManager {
	return &SessionManager{
		storageRoot:    root,
		history:        history,
		sessions:       make(map[string]*UploadSession),
		sessionsByPath: make(map[string]*UploadSession),
		reservations:   make(map[string]*UploadReservation),
		reservedPaths:  make(map[string]*UploadReservation),
	}
}

var (
	ErrSessionExists   = errors.New("upload with this id already exists")
	ErrInvalidFilename = errors.New("invalid filename")
)

func (m *SessionManager) StartUpload(id, filename string) (*UploadSession, error) {
	m.mu.Lock()
	if _, exists := m.sessions[id]; exists {
		m.mu.Unlock()
		return nil, ErrSessionExists
	}

	var (
		reservation, hasReservation = m.reservations[id]
		resolvedName                string
		subdir                      string
		relativePath                string
		filePath                    string
		downloadPath                string
	)

	if hasReservation {
		resolvedName = reservation.Filename
		subdir = reservation.Subdir
		relativePath = reservation.RelativePath
		filePath = reservation.FilePath
		downloadPath = reservation.DownloadPath
	} else {
		if strings.TrimSpace(filename) == "" {
			m.mu.Unlock()
			return nil, ErrInvalidFilename
		}

		safeName, err := sanitizeFilename(filename)
		if err != nil {
			m.mu.Unlock()
			return nil, err
		}

		subdir = time.Now().Format("2006-01")
		uniqueName, err := m.uniqueFilenameLocked(subdir, safeName)
		if err != nil {
			m.mu.Unlock()
			return nil, err
		}
		resolvedName = uniqueName
		relativePath = filepath.Join(subdir, resolvedName)
		filePath = filepath.Join(m.storageRoot, relativePath)
		downloadPath = fmt.Sprintf("/files/%s/%s", subdir, url.PathEscape(resolvedName))
	}

	if hasReservation {
		if _, conflict := m.sessionsByPath[relativePath]; conflict {
			m.mu.Unlock()
			return nil, ErrSessionExists
		}
		delete(m.reservations, id)
		delete(m.reservedPaths, reservation.RelativePath)
	}

	subdirDir := filepath.Join(m.storageRoot, subdir)
	if err := os.MkdirAll(subdirDir, 0o755); err != nil {
		m.mu.Unlock()
		return nil, err
	}

	file, err := os.OpenFile(filePath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o644)
	if err != nil {
		// restore reservation on failure
		if hasReservation {
			m.reservations[id] = reservation
			m.reservedPaths[reservation.RelativePath] = reservation
		}
		m.mu.Unlock()
		return nil, err
	}

	createdAt := time.Now()

	session := &UploadSession{
		id:           id,
		filename:     resolvedName,
		filePath:     filePath,
		writer:       file,
		createdAt:    createdAt,
		subdir:       subdir,
		relativePath: relativePath,
		downloadPath: downloadPath,
	}
	session.cond = sync.NewCond(&session.mu)

	m.sessions[id] = session
	m.sessionsByPath[relativePath] = session
	m.mu.Unlock()

	m.history.Begin(HistoryEntry{
		ID:         session.id,
		Filename:   session.filename,
		Path:       session.downloadPath,
		CreatedAt:  session.createdAt,
		InProgress: true,
	})
	return session, nil
}

func (m *SessionManager) ReserveUpload(filename string) (*UploadReservation, error) {
	if strings.TrimSpace(filename) == "" {
		return nil, ErrInvalidFilename
	}

	safeName, err := sanitizeFilename(filename)
	if err != nil {
		return nil, err
	}

	subdir := time.Now().Format("2006-01")

	m.mu.Lock()
	defer m.mu.Unlock()

	uniqueName, err := m.uniqueFilenameLocked(subdir, safeName)
	if err != nil {
		return nil, err
	}

	id, err := m.generateIDLocked()
	if err != nil {
		return nil, err
	}

	relativePath := filepath.Join(subdir, uniqueName)
	reservation := &UploadReservation{
		ID:           id,
		Filename:     uniqueName,
		Subdir:       subdir,
		RelativePath: relativePath,
		FilePath:     filepath.Join(m.storageRoot, relativePath),
		DownloadPath: fmt.Sprintf("/files/%s/%s", subdir, url.PathEscape(uniqueName)),
	}

	m.reservations[id] = reservation
	m.reservedPaths[relativePath] = reservation

	return reservation, nil
}

func (m *SessionManager) FinalizeUpload(session *UploadSession, finalizeErr error) {
	session.finalize(finalizeErr)
	if err := session.writer.Close(); err != nil {
		log.Printf("close writer for %s: %v", session.id, err)
	}

	if finalizeErr != nil {
		m.history.Fail(session.id)
		if err := os.Remove(session.filePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("cleanup file %s: %v", session.filePath, err)
		}
		m.mu.Lock()
		delete(m.sessions, session.id)
		delete(m.sessionsByPath, session.relativePath)
		m.mu.Unlock()
		return
    }

    if err := m.history.Complete(session.id, session.filename, session.downloadPath, session.size, time.Now()); err != nil {
        log.Printf("append history for %s: %v", session.id, err)
    }

    m.mu.Lock()
    delete(m.sessions, session.id)
    delete(m.sessionsByPath, session.relativePath)
    m.mu.Unlock()
}

func (m *SessionManager) inProgressBytes() uint64 {
	m.mu.RLock()
	sessions := make([]*UploadSession, 0, len(m.sessions))
	for _, session := range m.sessions {
		sessions = append(sessions, session)
	}
	m.mu.RUnlock()

	var total uint64
	for _, session := range sessions {
		session.mu.Lock()
		if !session.completed && session.size > 0 {
			total += uint64(session.size)
		}
		session.mu.Unlock()
	}
	return total
}

func (m *SessionManager) generateIDLocked() (string, error) {
	for attempts := 0; attempts < 1024; attempts++ {
		id, err := generateID()
		if err != nil {
			return "", err
		}
		if _, exists := m.sessions[id]; exists {
			continue
		}
		if _, exists := m.reservations[id]; exists {
			continue
		}
		return id, nil
	}
	return "", errors.New("unable to allocate unique upload id")
}

func (m *SessionManager) uniqueFilenameLocked(subdir, base string) (string, error) {
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if stem == "" {
		stem = base
		ext = ""
	}

	candidate := base
	for attempt := 0; attempt < 10000; attempt++ {
		relative := filepath.Join(subdir, candidate)
		if m.isPathAvailableLocked(relative) {
			return candidate, nil
		}

		nextIndex := attempt + 2
		candidate = fmt.Sprintf("%s_%d%s", stem, nextIndex, ext)
	}
	return "", fmt.Errorf("unable to allocate unique filename for %s", base)
}

func (m *SessionManager) isPathAvailableLocked(relativePath string) bool {
	if _, exists := m.sessionsByPath[relativePath]; exists {
		return false
	}
	if _, exists := m.reservedPaths[relativePath]; exists {
		return false
	}

	fullPath := filepath.Join(m.storageRoot, relativePath)
	_, err := os.Stat(fullPath)
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	return false
}

func (m *SessionManager) Get(id string) (*UploadSession, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	session, ok := m.sessions[id]
	return session, ok
}

func (m *SessionManager) GetByPath(relativePath string) (*UploadSession, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	session, ok := m.sessionsByPath[relativePath]
	return session, ok
}

type UploadSession struct {
	id           string
	filename     string
	filePath     string
	writer       *os.File
	createdAt    time.Time
	subdir       string
	relativePath string
	downloadPath string

	mu        sync.Mutex
	cond      *sync.Cond
	size      int64
	completed bool
	err       error
}

type UploadReservation struct {
	ID           string
	Filename     string
	Subdir       string
	RelativePath string
	FilePath     string
	DownloadPath string
}

func (s *UploadSession) Advance(n int64) {
	s.mu.Lock()
	s.size += n
	s.cond.Broadcast()
	s.mu.Unlock()
}

func (s *UploadSession) finalize(result error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.completed {
		return
	}
	s.err = result
	s.completed = true
	s.cond.Broadcast()
}

func (s *UploadSession) SizeIfComplete() (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.completed && s.err == nil {
		return s.size, true
	}
	return 0, false
}

func (s *UploadSession) NewReader() (*streamingReader, error) {
	file, err := os.Open(s.filePath)
	if err != nil {
		return nil, err
	}
	return &streamingReader{
		session: s,
		file:    file,
	}, nil
}

type streamingReader struct {
	session *UploadSession
	file    *os.File
	offset  int64
}

func (r *streamingReader) Read(p []byte) (int, error) {
	for {
		r.session.mu.Lock()
		for r.offset >= r.session.size && !r.session.completed && r.session.err == nil {
			r.session.cond.Wait()
		}
		size := r.session.size
		completed := r.session.completed
		err := r.session.err
		r.session.mu.Unlock()

		if r.offset < size {
			want := int64(len(p))
			if remain := size - r.offset; remain < want {
				want = remain
			}

			n, readErr := r.file.ReadAt(p[:want], r.offset)
			if n > 0 {
				r.offset += int64(n)
				return n, nil
			}
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				return 0, readErr
			}
			continue
		}

		if err != nil {
			return 0, err
		}

		if completed {
			return 0, io.EOF
		}
	}
}

func (r *streamingReader) Close() error {
	return r.file.Close()
}

type HistoryEntry struct {
	ID         string    `json:"id"`
	Filename   string    `json:"filename"`
	Size       int64     `json:"size"`
	Path       string    `json:"path"`
	CreatedAt  time.Time `json:"createdAt"`
	InProgress bool      `json:"inProgress"`
}

type HistoryResponse struct {
	ID           string    `json:"id"`
	Filename     string    `json:"filename"`
	Size         int64     `json:"size"`
	DownloadPath string    `json:"downloadPath"`
	DownloadURL  string    `json:"downloadURL"`
	CreatedAt    time.Time `json:"createdAt"`
	InProgress   bool      `json:"inProgress"`
}

func makeHistoryResponse(entry HistoryEntry, base string) HistoryResponse {
	return HistoryResponse{
		ID:           entry.ID,
		Filename:     entry.Filename,
		Size:         entry.Size,
		DownloadPath: entry.Path,
		DownloadURL:  base + entry.Path,
		CreatedAt:    entry.CreatedAt,
		InProgress:   entry.InProgress,
	}
}

func buildHistoryResponses(entries []HistoryEntry, base string) []HistoryResponse {
	out := make([]HistoryResponse, 0, len(entries))
	for _, entry := range entries {
		out = append(out, makeHistoryResponse(entry, base))
	}
	return out
}

func writeSSE(w http.ResponseWriter, event string, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		log.Printf("marshal sse payload: %v", err)
		return
	}
	if _, err := fmt.Fprintf(w, "event: %s\n", event); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
		return
	}
}

type HistoryStore struct {
	path      string
	mu        sync.RWMutex
	entries   []HistoryEntry
	watchers  map[int]chan []HistoryEntry
	nextWatch int
}

func NewHistoryStore(path string) (*HistoryStore, error) {
	store := &HistoryStore{
		path:     path,
		entries:  make([]HistoryEntry, 0, 10),
		watchers: make(map[int]chan []HistoryEntry),
	}

	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return store, nil
		}
		return nil, err
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var entry HistoryEntry
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			log.Printf("skip history line: %v", err)
			continue
		}
		store.entries = append(store.entries, entry)
	}

	if err := scanner.Err(); err != nil {
		return nil, err
	}

	if len(store.entries) > 10 {
		store.entries = store.entries[len(store.entries)-10:]
	}

	store.trimLocked()

	return store, nil
}

func (h *HistoryStore) List() []HistoryEntry {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]HistoryEntry, len(h.entries))
	copy(out, h.entries)
	return out
}

func (h *HistoryStore) Begin(entry HistoryEntry) {
	entry.CreatedAt = entry.CreatedAt.UTC()
	entry.InProgress = true

	h.mu.Lock()
	h.upsertLocked(entry)
	snapshot := h.snapshotLocked()
	watchers := h.collectWatchersLocked()
	h.mu.Unlock()

	broadcastHistory(watchers, snapshot)
}

func (h *HistoryStore) Complete(id, filename, path string, size int64, completedAt time.Time) error {
	h.mu.Lock()
	updated := false
	for i := range h.entries {
		if h.entries[i].ID == id {
			h.entries[i].Filename = filename
			h.entries[i].Path = path
			h.entries[i].Size = size
			h.entries[i].CreatedAt = completedAt.UTC()
			h.entries[i].InProgress = false
			updated = true
			break
		}
	}
	if !updated {
		h.entries = append(h.entries, HistoryEntry{
			ID:         id,
			Filename:   filename,
			Path:       path,
			Size:       size,
			CreatedAt:  completedAt.UTC(),
			InProgress: false,
		})
	}
	h.trimLocked()
	snapshot := h.snapshotLocked()
	watchers := h.collectWatchersLocked()
	err := h.persistLocked()
	h.mu.Unlock()
	if err != nil {
		return err
	}
	broadcastHistory(watchers, snapshot)
	return nil
}

func (h *HistoryStore) Fail(id string) {
	h.mu.Lock()
	for i := range h.entries {
		if h.entries[i].ID == id {
			h.entries = append(h.entries[:i], h.entries[i+1:]...)
			break
		}
	}
	snapshot := h.snapshotLocked()
	watchers := h.collectWatchersLocked()
	h.mu.Unlock()

	broadcastHistory(watchers, snapshot)
}

func (h *HistoryStore) persistLocked() error {
	file, err := os.OpenFile(h.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer file.Close()

	writer := bufio.NewWriter(file)
	for _, entry := range h.entries {
		if entry.InProgress {
			continue
		}
		payload, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		if _, err := writer.Write(payload); err != nil {
			return err
		}
		if err := writer.WriteByte('\n'); err != nil {
			return err
		}
	}
	return writer.Flush()
}

func (h *HistoryStore) upsertLocked(entry HistoryEntry) {
	for i := range h.entries {
		if h.entries[i].ID == entry.ID {
			h.entries[i] = entry
			return
		}
	}
	h.entries = append(h.entries, entry)
}

func (h *HistoryStore) trimLocked() {
	completed := 0
	for _, entry := range h.entries {
		if !entry.InProgress {
			completed++
		}
	}
	if completed <= 10 {
		return
	}

	toRemove := completed - 10
	filtered := make([]HistoryEntry, 0, len(h.entries)-toRemove)
	for _, entry := range h.entries {
		if !entry.InProgress && toRemove > 0 {
			toRemove--
			continue
		}
		filtered = append(filtered, entry)
	}
	h.entries = filtered
}

func (h *HistoryStore) snapshotLocked() []HistoryEntry {
	snapshot := make([]HistoryEntry, len(h.entries))
	copy(snapshot, h.entries)
	return snapshot
}

func (h *HistoryStore) collectWatchersLocked() []chan []HistoryEntry {
	watchers := make([]chan []HistoryEntry, 0, len(h.watchers))
	for _, ch := range h.watchers {
		watchers = append(watchers, ch)
	}
	return watchers
}

func broadcastHistory(watchers []chan []HistoryEntry, snapshot []HistoryEntry) {
	for _, ch := range watchers {
		if ch == nil {
			continue
		}
		func(target chan []HistoryEntry) {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("history watcher send failed: %v", r)
				}
			}()
			select {
			case target <- snapshot:
			default:
			}
		}(ch)
	}
}

func (h *HistoryStore) Subscribe(ctx context.Context) <-chan []HistoryEntry {
    ch := make(chan []HistoryEntry, 1)

    h.mu.Lock()
    id := h.nextWatch
    h.nextWatch++
    h.watchers[id] = ch
    initial := h.snapshotLocked()
    h.mu.Unlock()

    ch <- initial

    go func() {
        <-ctx.Done()
        h.mu.Lock()
        if watcher, ok := h.watchers[id]; ok {
            delete(h.watchers, id)
            close(watcher)
        }
        h.mu.Unlock()
    }()

    return ch
}

func generateID() (string, error) {
	buf := make([]byte, youtubeStyleIDLength)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}

	alphabet := []byte(idAlphabet)
	for i := range buf {
		buf[i] = alphabet[int(buf[i])%len(alphabet)]
	}
	return string(buf), nil
}

func sanitizeFilename(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", ErrInvalidFilename
	}

	name = filepath.Base(name)
	if name == "." || name == string(filepath.Separator) {
		return "", ErrInvalidFilename
	}

	replacer := strings.NewReplacer(
		"<", "_",
		">", "_",
		":", "_",
		"\"", "_",
		"/", "_",
		"\\", "_",
		"|", "_",
		"?", "_",
		"*", "_",
	)
	name = replacer.Replace(name)
	name = strings.Trim(name, " .")

	if name == "" {
		return "", ErrInvalidFilename
	}

	return name, nil
}

func buildContentDisposition(filename string) string {
	basename := strings.ReplaceAll(filename, `"`, `'`)
	escaped := url.PathEscape(filename)
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, basename, escaped)
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := &responseWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(ww, r)
		duration := time.Since(start)
		log.Printf("%s %s -> %d (%s)", r.Method, r.URL.Path, ww.status, duration)
	})
}

type responseWriter struct {
	http.ResponseWriter
	status int
}

func (w *responseWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func fraction(numerator, denominator uint64) float64 {
	if denominator == 0 {
		return 0
	}
	return float64(numerator) / float64(denominator)
}

func (w *responseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}
