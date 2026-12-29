package web

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"

	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
	"gitlab.durp.info/durfy/apps/autoripper/internal/plex"
	"gitlab.durp.info/durfy/apps/autoripper/internal/service"
)

// RequestHeader is a non-simple custom header required on mutating API routes to
// prevent cross-origin browser requests (CSRF) against the LAN service.
const RequestHeader = "X-AutoRipper-Request"

const maxJSONBodyBytes = 1 << 20 // 1 MiB

//go:embed templates/index.html
var templateFS embed.FS

var indexTmpl = template.Must(template.ParseFS(templateFS, "templates/index.html"))

// Server serves the embedded HTML UI and JSON/SSE API.
type Server struct {
	svc          *service.Service
	mux          *http.ServeMux
	allowedHosts map[string]struct{}
}

// NewServer creates an HTTP server for svc. Optional allowedHosts adds extra trusted
// hostnames (e.g. reverse-proxy FQDNs) in addition to literal IPs, localhost, and os.Hostname().
func NewServer(svc *service.Service, allowedHosts ...string) *Server {
	allowed := make(map[string]struct{})
	if h, err := os.Hostname(); err == nil {
		if norm := normalizeHost(h); norm != "" {
			allowed[norm] = struct{}{}
		}
	}
	for _, raw := range allowedHosts {
		for _, part := range strings.Split(raw, ",") {
			if norm := normalizeHost(part); norm != "" {
				allowed[norm] = struct{}{}
			}
		}
	}
	s := &Server{
		svc:          svc,
		mux:          http.NewServeMux(),
		allowedHosts: allowed,
	}
	s.routes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /", s.requireTrustedHost(s.handleIndex))
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /api/state", s.requireTrustedHost(s.handleState))
	s.mux.HandleFunc("GET /api/events", s.requireTrustedHost(s.handleEvents))
	s.mux.HandleFunc("POST /api/scan", s.requireSameOrigin(s.handleScan))
	s.mux.HandleFunc("POST /api/lookup", s.requireSameOrigin(s.handleLookup))
	s.mux.HandleFunc("POST /api/preview-path", s.requireSameOrigin(s.handlePreviewPath))
	s.mux.HandleFunc("POST /api/extract", s.requireSameOrigin(s.handleExtract))
	s.mux.HandleFunc("POST /api/cancel", s.requireSameOrigin(s.handleCancel))
	s.mux.HandleFunc("POST /api/eject", s.requireSameOrigin(s.handleEject))
}

func normalizeHost(hostport string) string {
	h := strings.TrimSpace(hostport)
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	} else if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
}

func (s *Server) isTrustedHost(hostport string) bool {
	h := normalizeHost(hostport)
	if h == "" {
		return false
	}
	// Literal IP addresses (IPv4/IPv6) and RFC 6761 localhost cannot be DNS-rebound.
	if net.ParseIP(h) != nil || h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	_, ok := s.allowedHosts[h]
	return ok
}

func (s *Server) requireTrustedHost(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.isTrustedHost(r.Host) {
			writeError(w, http.StatusForbidden, "untrusted Host header")
			return
		}
		next(w, r)
	}
}

func (s *Server) requireSameOrigin(next http.HandlerFunc) http.HandlerFunc {
	return s.requireTrustedHost(func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSpace(r.Header.Get(RequestHeader)) != "1" {
			writeError(w, http.StatusForbidden, "missing required "+RequestHeader+" header")
			return
		}
		if site := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); site != "" && site != "same-origin" && site != "none" {
			writeError(w, http.StatusForbidden, "cross-site request rejected")
			return
		}
		if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
			u, err := url.Parse(origin)
			if err != nil || u.Host == "" || !strings.EqualFold(u.Host, r.Host) {
				writeError(w, http.StatusForbidden, "cross-origin request rejected")
				return
			}
		}
		next(w, r)
	})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any, allowEmpty bool) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		if allowEmpty && err == io.EOF {
			return nil
		}
		return err
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		return errors.New("expected end of JSON body")
	}
	return nil
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{
		"status":  "ok",
		"version": s.svc.Version(),
	})
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	var buf bytes.Buffer
	err := indexTmpl.Execute(&buf, struct {
		Version string
	}{
		Version: s.svc.Version(),
	})
	if err != nil {
		http.Error(w, "UI template render failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) handleState(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.svc.State())
}

// Match http.ResponseController.Flush without committing the response headers.
func canFlush(w http.ResponseWriter) bool {
	for {
		switch v := w.(type) {
		case interface{ FlushError() error }, http.Flusher:
			return true
		case interface{ Unwrap() http.ResponseWriter }:
			w = v.Unwrap()
		default:
			return false
		}
	}
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if !canFlush(w) {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	ch, unsub := s.svc.Subscribe()
	defer unsub()
	s.streamEvents(w, r, ch)
}

func (s *Server) streamEvents(w http.ResponseWriter, r *http.Request, ch <-chan model.AppState) {
	rc := http.NewResponseController(w)
	started := false
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.svc.Done():
			return
		case st := <-ch:
			b, err := json.Marshal(st)
			if err != nil {
				if !started {
					writeError(w, http.StatusInternalServerError, "failed to encode response")
				}
				return
			}
			if !started {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Cache-Control", "no-cache")
				w.Header().Set("Connection", "keep-alive")
				started = true
			}
			if _, err := fmt.Fprintf(w, "event: state\ndata: %s\n\n", b); err != nil || rc.Flush() != nil {
				return
			}
		}
	}
}

func (s *Server) handleScan(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title string `json:"title"`
	}
	if err := decodeJSON(w, r, &body, true); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if err := s.svc.StartScan(body.Title); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "scanning"})
}

func (s *Server) handleLookup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title  string `json:"title"`
		Season int    `json:"season"`
	}
	if err := decodeJSON(w, r, &body, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if err := s.svc.Relookup(r.Context(), body.Title, body.Season); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.svc.State())
}

func (s *Server) handlePreviewPath(w http.ResponseWriter, r *http.Request) {
	var item model.ExtractItem
	if err := decodeJSON(w, r, &item, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	rel, err := plex.RelativePath(item.Kind, item.Media, item.Season, item.Episode, item.EpisodeTitle)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]string{"error": err.Error()})
		return
	}
	if model.IsBonus(item.Kind) {
		exists, err := plex.DestinationExists(s.svc.OutputDir(), rel)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "cannot check bonus destination")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"path": rel, "exists": exists})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"path": rel})
}

func (s *Server) handleExtract(w http.ResponseWriter, r *http.Request) {
	var req model.ExtractRequest
	if err := decodeJSON(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if err := s.svc.Extract(r.Context(), req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, s.svc.State())
}

func (s *Server) handleCancel(w http.ResponseWriter, _ *http.Request) {
	ok := s.svc.Cancel()
	writeJSON(w, http.StatusOK, map[string]bool{"cancelled": ok})
}

func (s *Server) handleEject(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.Eject(r.Context()); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.svc.State())
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		status = http.StatusInternalServerError
		b = []byte(`{"error":"failed to encode response"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
