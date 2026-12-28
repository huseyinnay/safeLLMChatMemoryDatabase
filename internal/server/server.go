package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"safellm-chat/internal/chat"
	"safellm-chat/internal/crypto"
	"safellm-chat/internal/netguard"
	"safellm-chat/internal/store"
)

// Config configures the zero-egress chat history HTTP API server.
type Config struct {
	Endpoint       *netguard.EndpointSpec
	Service        *chat.Service
	APIToken       string
	MaxRequestSize int64
	RequestTimeout time.Duration
}

// Server exposes the local-only, zero-logging chat history API.
type Server struct {
	cfg      Config
	httpSrv  *http.Server
	listener net.Listener
}

// New creates a new zero-egress chat API server.
func New(cfg Config) (*Server, error) {
	if cfg.Endpoint == nil {
		return nil, errors.New("server: validated local endpoint is required")
	}
	if cfg.Service == nil {
		return nil, errors.New("server: chat service is required")
	}
	if cfg.MaxRequestSize <= 0 {
		cfg.MaxRequestSize = 1 * 1024 * 1024 // 1 MiB
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = 3 * time.Minute
	}

	s := &Server{cfg: cfg}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", s.withGuards(s.handleHealth))
	mux.HandleFunc("POST /v1/chat", s.withGuards(s.handleChat))
	mux.HandleFunc("POST /v1/chat/stream", s.withGuards(s.handleChatStream))
	mux.HandleFunc("GET /v1/users/{id}/sessions", s.withGuards(s.handleListSessions))
	mux.HandleFunc("GET /v1/users/{id}/sessions/{session_id}/messages", s.withGuards(s.handleListMessages))
	mux.HandleFunc("DELETE /v1/users/{id}/sessions/{session_id}", s.withGuards(s.handleDeleteSession))
	mux.HandleFunc("DELETE /v1/users/{id}/sessions", s.withGuards(s.handleDeleteUserSessions))

	s.httpSrv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	return s, nil
}

func (s *Server) Handler() http.Handler { return s.httpSrv.Handler }

func (s *Server) Start() error {
	ep := s.cfg.Endpoint
	if ep.Network == "unix" {
		parent := filepath.Dir(ep.Address)
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return fmt.Errorf("server: create socket dir %q failed: %w", parent, err)
		}
		if err := os.Chmod(parent, 0o700); err != nil {
			return fmt.Errorf("server: chmod 0700 on %q failed: %w", parent, err)
		}
		_ = os.Remove(ep.Address)
	}

	ln, err := net.Listen(ep.Network, ep.Address)
	if err != nil {
		return fmt.Errorf("server: listen failed on %s://%s: %w", ep.Network, ep.Address, err)
	}

	if ep.Network == "unix" {
		if err := os.Chmod(ep.Address, 0o600); err != nil {
			_ = ln.Close()
			return fmt.Errorf("server: chmod 0600 on unix socket failed: %w", err)
		}
	}

	s.listener = ln
	err = s.httpSrv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (s *Server) Shutdown(ctx context.Context) error {
	err := s.httpSrv.Shutdown(ctx)
	if s.cfg.Endpoint.Network == "unix" {
		_ = os.Remove(s.cfg.Endpoint.Address)
	}
	return err
}

func (s *Server) withGuards(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, private")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")

		if s.cfg.APIToken != "" {
			auth := r.Header.Get("Authorization")
			const prefix = "Bearer "
			if !strings.HasPrefix(auth, prefix) {
				writeJSONError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			got := strings.TrimPrefix(auth, prefix)
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.APIToken)) != 1 {
				writeJSONError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
		}

		next(w, r)
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	dbOK := s.cfg.Service.PingStore(ctx) == nil
	llmOK := s.cfg.Service.PingLLM(ctx) == nil
	memOK := s.cfg.Service.PingMemory(ctx) == nil
	audit, _ := netguard.InspectNetworkIsolation()

	status := http.StatusOK
	state := "ok"
	if !dbOK || !llmOK || !memOK {
		status = http.StatusServiceUnavailable
		state = "degraded"
	}

	writeJSON(w, status, map[string]any{
		"status":         state,
		"postgres":       dbOK,
		"safellm":        llmOK,
		"memory_service": memOK,
		"encryption":     "AES-256-GCM",
		"prompt_logging": "disabled",
		"zero_egress":    audit != nil && audit.ZeroEgress,
		"listen_network": s.cfg.Endpoint.Network,
	})
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxRequestSize)
	defer r.Body.Close()

	payload, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "request payload invalid or exceeds size limit")
		return
	}
	defer crypto.Wipe(payload)

	var req chat.ChatRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "request body must be valid JSON")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestTimeout)
	defer cancel()

	resp, err := s.cfg.Service.Chat(ctx, req)
	if err != nil {
		switch {
		case errors.Is(err, chat.ErrInvalidInput):
			writeJSONError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, store.ErrForbidden):
			writeJSONError(w, http.StatusForbidden, "session belongs to another user")
		default:
			writeJSONError(w, http.StatusBadGateway, "chat or inference backend error")
		}
		return
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleChatStream(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxRequestSize)
	defer r.Body.Close()

	payload, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "request payload invalid or exceeds size limit")
		return
	}
	defer crypto.Wipe(payload)

	var req chat.ChatRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "request body must be valid JSON")
		return
	}

	flusher, canFlush := w.(http.Flusher)
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestTimeout)
	defer cancel()

	headersSent := false
	writeSSE := func(ev chat.StreamEvent) error {
		if !headersSent {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("X-Accel-Buffering", "no")
			w.Header().Set("Connection", "keep-alive")
			w.WriteHeader(http.StatusOK)
			headersSent = true
		}
		data, mErr := json.Marshal(ev)
		if mErr != nil {
			return mErr
		}
		defer crypto.Wipe(data)

		if _, wErr := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, data); wErr != nil {
			return wErr
		}
		if canFlush {
			flusher.Flush()
		}
		return nil
	}

	_, err = s.cfg.Service.ChatStream(ctx, req, writeSSE)
	if err != nil {
		if !headersSent {
			switch {
			case errors.Is(err, chat.ErrInvalidInput):
				writeJSONError(w, http.StatusBadRequest, err.Error())
			case errors.Is(err, store.ErrForbidden):
				writeJSONError(w, http.StatusForbidden, "session belongs to another user")
			default:
				writeJSONError(w, http.StatusBadGateway, "chat or inference backend error")
			}
			return
		}
		_ = writeSSE(chat.StreamEvent{Type: "error", Error: "stream interrupted"})
	}
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	userID := r.PathValue("id")
	limit, ok := parseLimit(r, 50)
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "invalid limit query parameter")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	sessions, err := s.cfg.Service.ListSessions(ctx, userID, limit)
	if err != nil {
		if errors.Is(err, chat.ErrInvalidInput) {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "failed listing sessions")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"user_id":  userID,
		"count":    len(sessions),
		"sessions": sessions,
	})
}

func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request) {
	userID := r.PathValue("id")
	sessionID := r.PathValue("session_id")
	limit, ok := parseLimit(r, 100)
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "invalid limit query parameter")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	msgs, err := s.cfg.Service.ListSessionMessages(ctx, userID, sessionID, limit)
	if err != nil {
		if errors.Is(err, chat.ErrInvalidInput) {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "failed listing session messages")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"user_id":    userID,
		"session_id": sessionID,
		"count":      len(msgs),
		"messages":   msgs,
	})
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	userID := r.PathValue("id")
	sessionID := r.PathValue("session_id")

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	deleted, err := s.cfg.Service.DeleteSession(ctx, userID, sessionID)
	if err != nil {
		if errors.Is(err, chat.ErrInvalidInput) {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "failed deleting session")
		return
	}
	if deleted == 0 {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"user_id":    userID,
		"session_id": sessionID,
		"deleted":    deleted,
	})
}

func (s *Server) handleDeleteUserSessions(w http.ResponseWriter, r *http.Request) {
	userID := r.PathValue("id")

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	deleted, err := s.cfg.Service.DeleteUserSessions(ctx, userID)
	if err != nil {
		if errors.Is(err, chat.ErrInvalidInput) {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "failed deleting user sessions")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"user_id": userID,
		"deleted": deleted,
	})
}

func parseLimit(r *http.Request, fallback int) (int, bool) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return fallback, true
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{
		"error": map[string]any{
			"message": msg,
			"code":    code,
		},
	})
}
