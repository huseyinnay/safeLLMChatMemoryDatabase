package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"safellm-chat/internal/chat"
	"safellm-chat/internal/memclient"
	"safellm-chat/internal/netguard"
	"safellm-chat/internal/safellm"
	"safellm-chat/internal/store"
)

type memStore struct {
	sessions map[string]store.Session
	msgs     map[string][]store.Message
}

func (m *memStore) EnsureSession(_ context.Context, userID, sessionID, title string) error {
	if s, ok := m.sessions[sessionID]; ok {
		if s.UserID != userID {
			return store.ErrForbidden
		}
		return nil
	}
	now := time.Now()
	m.sessions[sessionID] = store.Session{ID: sessionID, UserID: userID, Title: title, CreatedAt: now, UpdatedAt: now}
	return nil
}
func (m *memStore) AppendMessage(_ context.Context, userID, sessionID, role, content string) (int64, error) {
	id := int64(len(m.msgs[sessionID]) + 1)
	m.msgs[sessionID] = append(m.msgs[sessionID], store.Message{ID: id, SessionID: sessionID, UserID: userID, Role: role, Content: content, CreatedAt: time.Now()})
	return id, nil
}
func (m *memStore) RecentMessages(_ context.Context, userID, sessionID string, _ int) ([]store.Message, error) {
	if s, ok := m.sessions[sessionID]; !ok || s.UserID != userID {
		return nil, nil
	}
	return append([]store.Message(nil), m.msgs[sessionID]...), nil
}
func (m *memStore) ListSessions(_ context.Context, userID string, _ int) ([]store.Session, error) {
	var out []store.Session
	for _, s := range m.sessions {
		if s.UserID == userID {
			out = append(out, s)
		}
	}
	return out, nil
}
func (m *memStore) ListSessionMessages(ctx context.Context, userID, sessionID string, limit int) ([]store.Message, error) {
	return m.RecentMessages(ctx, userID, sessionID, limit)
}
func (m *memStore) DeleteSession(_ context.Context, userID, sessionID string) (int64, error) {
	if s, ok := m.sessions[sessionID]; !ok || s.UserID != userID {
		return 0, nil
	}
	delete(m.sessions, sessionID)
	delete(m.msgs, sessionID)
	return 1, nil
}
func (m *memStore) DeleteUserSessions(_ context.Context, userID string) (int64, error) {
	var n int64
	for id, s := range m.sessions {
		if s.UserID == userID {
			delete(m.sessions, id)
			delete(m.msgs, id)
			n++
		}
	}
	return n, nil
}
func (m *memStore) Ping(context.Context) error { return nil }
func (m *memStore) Close()                     {}

type stubLLM struct{}

func (stubLLM) Health(context.Context) error { return nil }
func (stubLLM) Chat(context.Context, safellm.ChatRequest) (*safellm.ChatResponse, error) {
	return &safellm.ChatResponse{Model: "stub", Content: "Merhaba!"}, nil
}
func (stubLLM) ChatStream(_ context.Context, _ safellm.ChatRequest, onDelta func(string) error) (*safellm.ChatResponse, error) {
	if onDelta != nil {
		_ = onDelta("Selam ")
		_ = onDelta("Ali!")
	}
	return &safellm.ChatResponse{Model: "stub", Content: "Selam Ali!"}, nil
}

type stubMem struct{}

func (stubMem) Health(context.Context) error { return nil }
func (stubMem) ListMemories(context.Context, string, int) ([]memclient.MemoryItem, error) {
	return nil, nil
}
func (stubMem) SearchMemories(context.Context, string, string, int) ([]memclient.MemoryItem, error) {
	return nil, nil
}
func (stubMem) TriggerExtract(context.Context, string, string) error { return nil }

func TestHTTPChatEndpointsAndAuth(t *testing.T) {
	st := &memStore{sessions: make(map[string]store.Session), msgs: make(map[string][]store.Message)}
	svc, err := chat.NewService(chat.Config{Store: st, LLM: stubLLM{}, Memory: stubMem{}})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ep, _ := netguard.ValidateLocalEndpoint("127.0.0.1:8091")
	srv, err := New(Config{Endpoint: ep, Service: svc, APIToken: "chat-secret"})
	if err != nil {
		t.Fatalf("New server: %v", err)
	}
	h := srv.Handler()

	// 1. Unauthorized must fail with 401
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/health", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	// 2. POST /v1/chat
	req := httptest.NewRequest(http.MethodPost, "/v1/chat", bytes.NewBufferString(`{"user_id":"ali","message":"Selam"}`))
	req.Header.Set("Authorization", "Bearer chat-secret")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /v1/chat expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var chatResp chat.ChatResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &chatResp)
	if chatResp.SessionID == "" {
		t.Fatal("expected generated session_id")
	}

	// 3. Bob trying to use Ali's session_id must get 403
	req = httptest.NewRequest(http.MethodPost, "/v1/chat", bytes.NewBufferString(`{"user_id":"bob","session_id":"`+chatResp.SessionID+`","message":"Hi"}`))
	req.Header.Set("Authorization", "Bearer chat-secret")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-user session access, got %d", rec.Code)
	}

	// 4. GET /v1/users/ali/sessions/{session_id}/messages
	req = httptest.NewRequest(http.MethodGet, "/v1/users/ali/sessions/"+chatResp.SessionID+"/messages", nil)
	req.Header.Set("Authorization", "Bearer chat-secret")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET messages expected 200, got %d", rec.Code)
	}

	// 4b. POST /v1/chat/stream (SSE)
	req = httptest.NewRequest(http.MethodPost, "/v1/chat/stream", bytes.NewBufferString(`{"user_id":"ali","session_id":"`+chatResp.SessionID+`","message":"Stream"}`))
	req.Header.Set("Authorization", "Bearer chat-secret")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("POST /v1/chat/stream expected 200 SSE, got %d ct=%s", rec.Code, rec.Header().Get("Content-Type"))
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("event: delta")) || !bytes.Contains(rec.Body.Bytes(), []byte("event: done")) {
		t.Fatalf("missing SSE events in body: %s", rec.Body.String())
	}

	// 5. DELETE /v1/users/ali/sessions/{session_id}
	req = httptest.NewRequest(http.MethodDelete, "/v1/users/ali/sessions/"+chatResp.SessionID, nil)
	req.Header.Set("Authorization", "Bearer chat-secret")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE session expected 200, got %d", rec.Code)
	}
}
