package chat

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"safellm-chat/internal/memclient"
	"safellm-chat/internal/safellm"
	"safellm-chat/internal/store"
)

type fakeStore struct {
	mu       sync.Mutex
	nextID   int64
	sessions map[string]store.Session
	messages map[string][]store.Message
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		sessions: make(map[string]store.Session),
		messages: make(map[string][]store.Message),
	}
}

func (f *fakeStore) EnsureSession(_ context.Context, userID, sessionID, defaultTitle string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.sessions[sessionID]; ok {
		if s.UserID != userID {
			return store.ErrForbidden
		}
		return nil
	}
	now := time.Now()
	f.sessions[sessionID] = store.Session{ID: sessionID, UserID: userID, Title: defaultTitle, CreatedAt: now, UpdatedAt: now}
	return nil
}

func (f *fakeStore) AppendMessage(_ context.Context, userID, sessionID, role, content string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	msg := store.Message{ID: f.nextID, SessionID: sessionID, UserID: userID, Role: role, Content: content, CreatedAt: time.Now()}
	f.messages[sessionID] = append(f.messages[sessionID], msg)
	return f.nextID, nil
}

func (f *fakeStore) RecentMessages(_ context.Context, userID, sessionID string, limit int) ([]store.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sessions[sessionID]
	if !ok || s.UserID != userID {
		return nil, nil
	}
	list := f.messages[sessionID]
	if len(list) > limit {
		list = list[len(list)-limit:]
	}
	out := make([]store.Message, len(list))
	copy(out, list)
	return out, nil
}

func (f *fakeStore) ListSessions(_ context.Context, userID string, _ int) ([]store.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.Session
	for _, s := range f.sessions {
		if s.UserID == userID {
			out = append(out, s)
		}
	}
	return out, nil
}

func (f *fakeStore) ListSessionMessages(ctx context.Context, userID, sessionID string, limit int) ([]store.Message, error) {
	return f.RecentMessages(ctx, userID, sessionID, limit)
}

func (f *fakeStore) DeleteSession(_ context.Context, userID, sessionID string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sessions[sessionID]
	if !ok || s.UserID != userID {
		return 0, nil
	}
	delete(f.sessions, sessionID)
	delete(f.messages, sessionID)
	return 1, nil
}

func (f *fakeStore) DeleteUserSessions(_ context.Context, userID string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for id, s := range f.sessions {
		if s.UserID == userID {
			delete(f.sessions, id)
			delete(f.messages, id)
			n++
		}
	}
	return n, nil
}

func (f *fakeStore) Ping(context.Context) error { return nil }
func (f *fakeStore) Close()                     {}

type fakeLLM struct {
	mu       sync.Mutex
	lastMsgs []safellm.Message
}

func (l *fakeLLM) Health(context.Context) error { return nil }
func (l *fakeLLM) Chat(_ context.Context, req safellm.ChatRequest) (*safellm.ChatResponse, error) {
	l.mu.Lock()
	l.lastMsgs = append([]safellm.Message(nil), req.Messages...)
	l.mu.Unlock()
	return &safellm.ChatResponse{Model: "qwen2.5-7b", Content: "Yanıt alındı."}, nil
}
func (l *fakeLLM) ChatStream(_ context.Context, req safellm.ChatRequest, onDelta func(string) error) (*safellm.ChatResponse, error) {
	l.mu.Lock()
	l.lastMsgs = append([]safellm.Message(nil), req.Messages...)
	l.mu.Unlock()
	for _, tok := range []string{"Merhaba ", "dünya!"} {
		if onDelta != nil {
			if err := onDelta(tok); err != nil {
				return nil, err
			}
		}
	}
	return &safellm.ChatResponse{Model: "qwen2.5-7b", Content: "Merhaba dünya!"}, nil
}

type fakeMem struct {
	mu        sync.Mutex
	extracted []string
}

func (m *fakeMem) Health(context.Context) error { return nil }
func (m *fakeMem) ListMemories(_ context.Context, userID string, _ int) ([]memclient.MemoryItem, error) {
	if userID == "alice" {
		return []memclient.MemoryItem{{ID: 1, Category: "profile", Fact: "Adı Ali"}}, nil
	}
	return nil, nil
}
func (m *fakeMem) SearchMemories(ctx context.Context, userID, _ string, limit int) ([]memclient.MemoryItem, error) {
	return m.ListMemories(ctx, userID, limit)
}
func (m *fakeMem) TriggerExtract(_ context.Context, userID, message string) error {
	m.mu.Lock()
	m.extracted = append(m.extracted, userID+":"+message)
	m.mu.Unlock()
	return nil
}

func TestMultiTurnChatMemoryAndSessionIsolation(t *testing.T) {
	st := newFakeStore()
	llm := &fakeLLM{}
	mem := &fakeMem{}
	svc, err := NewService(Config{Store: st, LLM: llm, Memory: mem})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	ctx := context.Background()

	// Turn 1: auto-generates session_id, injects alice's 1 memory, 0 history
	r1, err := svc.Chat(ctx, ChatRequest{UserID: "alice", Message: "Merhaba!"})
	if err != nil {
		t.Fatalf("Turn 1 failed: %v", err)
	}
	if r1.SessionID == "" || r1.MemoriesUsed != 1 || r1.HistoryMessagesUsed != 0 {
		t.Fatalf("unexpected Turn 1 response: %+v", r1)
	}

	// Turn 2: same session_id -> should include 2 history messages (user + assistant)
	r2, err := svc.Chat(ctx, ChatRequest{UserID: "alice", SessionID: r1.SessionID, Message: "Devam edelim"})
	if err != nil {
		t.Fatalf("Turn 2 failed: %v", err)
	}
	if r2.HistoryMessagesUsed != 2 {
		t.Fatalf("expected 2 history messages on Turn 2, got %d", r2.HistoryMessagesUsed)
	}

	// Cross-user session hijack MUST return ErrForbidden
	_, err = svc.Chat(ctx, ChatRequest{UserID: "bob", SessionID: r1.SessionID, Message: "Sızma denemesi"})
	if !errors.Is(err, store.ErrForbidden) {
		t.Fatalf("expected ErrForbidden for bob using alice's session, got: %v", err)
	}

	// Wait for background extract triggers
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	svc.WaitBackground(waitCtx)

	mem.mu.Lock()
	gotExtracted := len(mem.extracted)
	mem.mu.Unlock()
	if gotExtracted != 2 {
		t.Fatalf("expected 2 async extract triggers, got %d", gotExtracted)
	}

	// Turn 3: SSE Streaming turn on same session
	var events []StreamEvent
	r3, err := svc.ChatStream(ctx, ChatRequest{UserID: "alice", SessionID: r1.SessionID, Message: "Stream test"}, func(ev StreamEvent) error {
		events = append(events, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("ChatStream failed: %v", err)
	}
	if r3.Answer != "Merhaba dünya!" || len(events) != 4 || events[0].Type != "meta" || events[3].Type != "done" {
		t.Fatalf("unexpected stream result: resp=%+v events=%+v", r3, events)
	}
}
