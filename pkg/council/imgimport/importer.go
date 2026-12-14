package imgimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultMaxBytes is the default maximum raw OCI tar size accepted per import (2 GiB).
	DefaultMaxBytes int64 = 2 << 30
	// DefaultMaxImages is the default cap on distinct teknoir.local/* tags in containerd.
	DefaultMaxImages = 64
	// DefaultTimeout is the default per-import deadline.
	DefaultTimeout = 5 * time.Minute
)

// ErrNotFound is returned by Store.Delete when an image does not exist.
var ErrNotFound = errors.New("image not found")

// ImageRecord describes one teknoir.local/* image in containerd.
type ImageRecord struct {
	Name      string    `json:"name"`
	Digest    string    `json:"digest"`
	CreatedAt time.Time `json:"createdAt,omitempty"`
}

// Store is the containerd backend used by Server.
type Store interface {
	// Import ingests a sanitized single-image OCI tar stream into containerd under targetName
	// and unpacks it for the host platform before recording the image.
	Import(ctx context.Context, targetName string, sanitizedTar io.Reader) (ImageRecord, error)
	// List returns all teknoir.local/* images in the configured namespace.
	List(ctx context.Context) ([]ImageRecord, error)
	// Delete removes a single teknoir.local/* image synchronously.
	Delete(ctx context.Context, targetName string) error
	// Healthy reports whether the containerd socket is reachable.
	Healthy(ctx context.Context) error
	// Close releases the underlying client connection.
	Close() error
}

// Config configures a scoped image-importer HTTP Server.
type Config struct {
	Store     Store
	MaxBytes  int64
	MaxImages int
	Timeout   time.Duration
	Logf      func(format string, args ...any)
}

// Server serves the strictly-scoped HTTP image import API:
//   - GET    /healthz
//   - PUT    /v1/import?name=teknoir.local/<app>:<tag>
//   - GET    /v1/images
//   - DELETE /v1/images?name=teknoir.local/<app>:<tag>
//
// Every other path or method returns 404 or 405. All writes are serialized and restricted to
// teknoir.local/<app>:<tag> so system images in k8s.io can never be overwritten or listed.
type Server struct {
	store     Store
	maxBytes  int64
	maxImages int
	timeout   time.Duration
	logf      func(string, ...any)

	baseCtx    context.Context
	baseCancel context.CancelFunc
	httpSrv    *http.Server

	// opMu serializes imports and deletes so quota checks and containerd unpacks do not race
	// or spike memory concurrently on small VMs.
	opMu chan struct{}
}

// New constructs a Server from cfg.
func New(cfg Config) (*Server, error) {
	if cfg.Store == nil {
		return nil, errors.New("imgimport: store is required")
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = DefaultMaxBytes
	}
	if cfg.MaxImages <= 0 {
		cfg.MaxImages = DefaultMaxImages
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	baseCtx, baseCancel := context.WithCancel(context.Background())
	s := &Server{
		store:      cfg.Store,
		maxBytes:   cfg.MaxBytes,
		maxImages:  cfg.MaxImages,
		timeout:    cfg.Timeout,
		logf:       cfg.Logf,
		baseCtx:    baseCtx,
		baseCancel: baseCancel,
		opMu:       make(chan struct{}, 1),
	}
	s.httpSrv = &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    8192,
		BaseContext: func(net.Listener) context.Context {
			return s.baseCtx
		},
	}
	return s, nil
}

// Serve accepts HTTP connections on ln until Shutdown is called.
func (s *Server) Serve(ln net.Listener) error {
	err := s.httpSrv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown cancels active imports and closes the HTTP server cleanly.
func (s *Server) Shutdown(ctx context.Context) error {
	s.baseCancel()
	err := s.httpSrv.Shutdown(ctx)
	if err != nil {
		_ = s.httpSrv.Close()
	}
	return err
}

// ServeHTTP enforces the strict route allowlist.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Reject raw path tricks (percent-encoded slashes, dot segments, backslashes, double slashes).
	rawPath := r.URL.EscapedPath()
	if rawPath != r.URL.Path || strings.Contains(rawPath, "..") || strings.Contains(rawPath, "//") {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}

	switch r.URL.Path {
	case "/healthz":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.handleHealthz(w, r)
	case "/v1/import":
		if r.Method != http.MethodPut && r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.handleImport(w, r)
	case "/v1/images":
		switch r.Method {
		case http.MethodGet:
			s.handleList(w, r)
		case http.MethodDelete:
			s.handleDelete(w, r)
		default:
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	default:
		writeJSONError(w, http.StatusNotFound, "not found")
	}
}

func (s *Server) acquireOp(ctx context.Context) error {
	select {
	case s.opMu <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) releaseOp() {
	<-s.opMu
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if err := s.store.Healthy(ctx); err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "containerd unavailable")
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write([]byte("ok\n"))
	}
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	all, err := s.store.List(ctx)
	if err != nil {
		s.logf("list images failed: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "list images failed")
		return
	}
	// Defense in depth: never return any image outside teknoir.local/ even if a store returned one.
	filtered := make([]ImageRecord, 0, len(all))
	for _, img := range all {
		if strings.HasPrefix(img.Name, ImagePrefix) {
			filtered = append(filtered, img)
		}
	}
	sort.Slice(filtered, func(i, j int) bool {
		return filtered[i].Name < filtered[j].Name
	})
	writeJSON(w, http.StatusOK, map[string]any{"images": filtered})
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if err := ValidateImageName(name); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := s.acquireOp(ctx); err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "busy or canceled")
		return
	}
	defer s.releaseOp()

	if err := s.store.Delete(ctx, name); err != nil {
		if errors.Is(err, ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "image not found")
			return
		}
		s.logf("delete %s failed: %v", name, err)
		writeJSONError(w, http.StatusInternalServerError, "delete failed")
		return
	}
	s.logf("deleted %s", name)
	writeJSON(w, http.StatusOK, map[string]any{"deleted": name})
}

func (s *Server) handleImport(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if err := ValidateImageName(name); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.timeout)
	defer cancel()
	if err := s.acquireOp(ctx); err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "importer busy or canceled")
		return
	}
	defer s.releaseOp()

	// Enforce image count cap before ingesting any bytes (overwriting an existing tag is allowed).
	existing, err := s.store.List(ctx)
	if err != nil {
		s.logf("quota check failed for %s: %v", name, err)
		writeJSONError(w, http.StatusInternalServerError, "failed to check image quota")
		return
	}
	var ownedCount int
	var exists bool
	for _, img := range existing {
		if !strings.HasPrefix(img.Name, ImagePrefix) {
			continue
		}
		ownedCount++
		if img.Name == name {
			exists = true
		}
	}
	if !exists && ownedCount >= s.maxImages {
		writeJSONError(w, http.StatusInsufficientStorage,
			fmt.Sprintf("image limit reached (%d %s* images); delete old tags with teknoirbot-build --delete <app>:<tag>", s.maxImages, ImagePrefix))
		return
	}

	// Stream the uploaded tar through SanitizeOCITar directly into containerd's content store.
	pr, pw := io.Pipe()
	var (
		wg          sync.WaitGroup
		bytesRead   int64
		sanitizeErr error
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		n, serr := SanitizeOCITar(r.Body, pw, name, s.maxBytes)
		bytesRead = n
		sanitizeErr = serr
		if serr != nil {
			_ = pw.CloseWithError(serr)
		} else {
			_ = pw.Close()
		}
	}()

	rec, importErr := s.store.Import(ctx, name, pr)
	_ = pr.Close()
	wg.Wait()

	if sanitizeErr != nil {
		if errors.Is(sanitizeErr, ErrTooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("archive exceeds %d bytes", s.maxBytes))
			return
		}
		writeJSONError(w, http.StatusBadRequest, sanitizeErr.Error())
		return
	}
	if importErr != nil {
		s.logf("import %s failed: %v", name, importErr)
		if errors.Is(importErr, context.DeadlineExceeded) {
			writeJSONError(w, http.StatusGatewayTimeout, "import timed out")
			return
		}
		if errors.Is(importErr, context.Canceled) {
			writeJSONError(w, http.StatusRequestTimeout, "import canceled")
			return
		}
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("containerd import failed: %v", importErr))
		return
	}
	if rec.Name != name {
		s.logf("store returned unexpected image name %q for %q", rec.Name, name)
		writeJSONError(w, http.StatusInternalServerError, "unexpected image name")
		return
	}
	s.logf("imported %s (%s, %d bytes)", rec.Name, rec.Digest, bytesRead)
	writeJSON(w, http.StatusOK, map[string]any{
		"image":  rec.Name,
		"digest": rec.Digest,
		"size":   bytesRead,
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
