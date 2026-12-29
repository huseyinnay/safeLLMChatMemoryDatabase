package chat

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"safellm-chat/internal/crypto"
	"safellm-chat/internal/memclient"
	"safellm-chat/internal/safellm"
	"safellm-chat/internal/store"
)

// ErrInvalidInput indicates a client validation error.
var ErrInvalidInput = errors.New("invalid input")

// ChatRequest is the input payload for POST /v1/chat.
type ChatRequest struct {
	UserID       string  `json:"user_id"`
	SessionID    string  `json:"session_id,omitempty"` // auto-generated UUID v4 if omitted
	Message      string  `json:"message"`
	HistoryLimit int     `json:"history_limit,omitempty"`
	MemoryLimit  int     `json:"memory_limit,omitempty"`
	Temperature  float64 `json:"temperature,omitempty"`
	MaxTokens    int     `json:"max_tokens,omitempty"`
}

// ChatResponse is returned by POST /v1/chat.
type ChatResponse struct {
	SessionID           string        `json:"session_id"`
	UserID              string        `json:"user_id"`
	Answer              string        `json:"answer"`
	MemoriesUsed        int           `json:"memories_used"`
	HistoryMessagesUsed int           `json:"history_messages_used"`
	Model               string        `json:"model,omitempty"`
	Usage               safellm.Usage `json:"usage,omitempty"`
}

// StreamEvent represents a single SSE event emitted by POST /v1/chat/stream.
type StreamEvent struct {
	Type                string         `json:"type"` // "meta", "delta", "done", "error"
	SessionID           string         `json:"session_id,omitempty"`
	Delta               string         `json:"delta,omitempty"`
	MemoriesUsed        int            `json:"memories_used,omitempty"`
	HistoryMessagesUsed int            `json:"history_messages_used,omitempty"`
	Model               string         `json:"model,omitempty"`
	Usage               *safellm.Usage `json:"usage,omitempty"`
	Error               string         `json:"error,omitempty"`
}

// Service coordinates encrypted chat history, long-term memory retrieval/extraction
// via safeLLMMemoryDatabase, and inference via safeLLMEngine.
type Service struct {
	store               store.Store
	llm                 safellm.Client
	mem                 memclient.Client
	defaultHistoryLimit int
	defaultMemoryLimit  int
	extractSem          chan struct{}
	bgWG                sync.WaitGroup
}

// Config configures the chat Service.
type Config struct {
	Store               store.Store
	LLM                 safellm.Client
	Memory              memclient.Client
	DefaultHistoryLimit int
	DefaultMemoryLimit  int
	MaxConcurrentJobs   int
}

// NewService creates a chat Service.
func NewService(cfg Config) (*Service, error) {
	if cfg.Store == nil {
		return nil, errors.New("chat: store is required")
	}
	if cfg.LLM == nil {
		return nil, errors.New("chat: safeLLMEngine client is required")
	}
	if cfg.Memory == nil {
		return nil, errors.New("chat: memory client is required")
	}
	if cfg.DefaultHistoryLimit <= 0 {
		cfg.DefaultHistoryLimit = 20
	}
	if cfg.DefaultMemoryLimit <= 0 {
		cfg.DefaultMemoryLimit = 15
	}
	if cfg.MaxConcurrentJobs <= 0 {
		cfg.MaxConcurrentJobs = 8
	}
	return &Service{
		store:               cfg.Store,
		llm:                 cfg.LLM,
		mem:                 cfg.Memory,
		defaultHistoryLimit: cfg.DefaultHistoryLimit,
		defaultMemoryLimit:  cfg.DefaultMemoryLimit,
		extractSem:          make(chan struct{}, cfg.MaxConcurrentJobs),
	}, nil
}

// ValidateID validates user_id and session_id formats strictly.
func ValidateID(field, id string) error {
	if len(id) < 1 || len(id) > 128 {
		return fmt.Errorf("%w: %s must be 1..128 characters", ErrInvalidInput, field)
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '.' || c == ':' || c == '@'
		if !ok {
			return fmt.Errorf("%w: %s contains disallowed character", ErrInvalidInput, field)
		}
	}
	return nil
}

type preparedTurn struct {
	userID       string
	sessionID    string
	message      string
	memoriesUsed int
	historyUsed  int
	llmMessages  []safellm.Message
}

func (s *Service) prepareTurn(ctx context.Context, req ChatRequest) (*preparedTurn, error) {
	userID := strings.TrimSpace(req.UserID)
	if err := ValidateID("user_id", userID); err != nil {
		return nil, err
	}

	message := strings.TrimSpace(req.Message)
	if message == "" {
		return nil, fmt.Errorf("%w: message is required", ErrInvalidInput)
	}
	if req.Temperature < 0 || req.Temperature > 2.0 {
		return nil, fmt.Errorf("%w: temperature must be between 0.0 and 2.0", ErrInvalidInput)
	}
	if req.MaxTokens < 0 || req.MaxTokens > 4096 {
		return nil, fmt.Errorf("%w: max_tokens must be between 0 and 4096", ErrInvalidInput)
	}

	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		var err error
		sessionID, err = crypto.NewUUIDv4()
		if err != nil {
			return nil, fmt.Errorf("chat: generate session_id failed: %w", err)
		}
	} else if err := ValidateID("session_id", sessionID); err != nil {
		return nil, err
	}

	historyLimit := req.HistoryLimit
	if historyLimit <= 0 {
		historyLimit = s.defaultHistoryLimit
	}
	if historyLimit > 100 {
		historyLimit = 100
	}

	memoryLimit := req.MemoryLimit
	if memoryLimit <= 0 {
		memoryLimit = s.defaultMemoryLimit
	}
	if memoryLimit > 50 {
		memoryLimit = 50
	}

	if err := s.store.EnsureSession(ctx, userID, sessionID, makeSessionTitle(message)); err != nil {
		return nil, err
	}

	// Fetch query-relevant long-term memories via pgvector search (gracefully degrade to empty if unavailable).
	memCtx, memCancel := context.WithTimeout(ctx, 5*time.Second)
	memories, _ := s.mem.SearchMemories(memCtx, userID, message, memoryLimit)
	memCancel()

	// Load recent session history for this user+session.
	history, err := s.store.RecentMessages(ctx, userID, sessionID, historyLimit)
	if err != nil {
		return nil, fmt.Errorf("chat: load history failed: %w", err)
	}

	messages := make([]safellm.Message, 0, len(history)+2)
	messages = append(messages, safellm.Message{
		Role:    "system",
		Content: buildSystemPrompt(memories),
	})
	for _, h := range history {
		messages = append(messages, safellm.Message{
			Role:    h.Role,
			Content: h.Content,
		})
	}
	messages = append(messages, safellm.Message{
		Role:    "user",
		Content: message,
	})

	return &preparedTurn{
		userID:       userID,
		sessionID:    sessionID,
		message:      message,
		memoriesUsed: len(memories),
		historyUsed:  len(history),
		llmMessages:  messages,
	}, nil
}

// Chat executes a stateful multi-turn conversation turn synchronously.
func (s *Service) Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	prep, err := s.prepareTurn(ctx, req)
	if err != nil {
		return nil, err
	}

	llmResp, err := s.llm.Chat(ctx, safellm.ChatRequest{
		Messages:    prep.llmMessages,
		Temperature: req.Temperature,
		MaxTokens:   req.MaxTokens,
		Stream:      false,
	})
	if err != nil {
		return nil, fmt.Errorf("chat: llm inference failed: %w", err)
	}

	if _, err := s.store.AppendMessage(ctx, prep.userID, prep.sessionID, "user", prep.message); err != nil {
		return nil, fmt.Errorf("chat: persist user message failed: %w", err)
	}
	if _, err := s.store.AppendMessage(ctx, prep.userID, prep.sessionID, "assistant", llmResp.Content); err != nil {
		return nil, fmt.Errorf("chat: persist assistant message failed: %w", err)
	}

	s.enqueueMemoryExtract(prep.userID, prep.message)

	return &ChatResponse{
		SessionID:           prep.sessionID,
		UserID:              prep.userID,
		Answer:              llmResp.Content,
		MemoriesUsed:        prep.memoriesUsed,
		HistoryMessagesUsed: prep.historyUsed,
		Model:               llmResp.Model,
		Usage:               llmResp.Usage,
	}, nil
}

// ChatStream executes a stateful multi-turn conversation turn over Server-Sent Events (SSE),
// emitting "meta", token-by-token "delta", and "done" events while persisting encrypted turns.
func (s *Service) ChatStream(ctx context.Context, req ChatRequest, emit func(StreamEvent) error) (*ChatResponse, error) {
	prep, err := s.prepareTurn(ctx, req)
	if err != nil {
		return nil, err
	}

	if emit != nil {
		if err := emit(StreamEvent{
			Type:                "meta",
			SessionID:           prep.sessionID,
			MemoriesUsed:        prep.memoriesUsed,
			HistoryMessagesUsed: prep.historyUsed,
		}); err != nil {
			return nil, err
		}
	}

	llmResp, err := s.llm.ChatStream(ctx, safellm.ChatRequest{
		Messages:    prep.llmMessages,
		Temperature: req.Temperature,
		MaxTokens:   req.MaxTokens,
		Stream:      true,
	}, func(delta string) error {
		if emit == nil {
			return nil
		}
		return emit(StreamEvent{
			Type:  "delta",
			Delta: delta,
		})
	})
	if err != nil {
		return nil, fmt.Errorf("chat: llm stream failed: %w", err)
	}

	saveCtx, saveCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer saveCancel()

	if _, err := s.store.AppendMessage(saveCtx, prep.userID, prep.sessionID, "user", prep.message); err != nil {
		return nil, fmt.Errorf("chat: persist user message failed: %w", err)
	}
	if _, err := s.store.AppendMessage(saveCtx, prep.userID, prep.sessionID, "assistant", llmResp.Content); err != nil {
		return nil, fmt.Errorf("chat: persist assistant message failed: %w", err)
	}

	s.enqueueMemoryExtract(prep.userID, prep.message)

	if emit != nil {
		usageCopy := llmResp.Usage
		if err := emit(StreamEvent{
			Type:                "done",
			SessionID:           prep.sessionID,
			MemoriesUsed:        prep.memoriesUsed,
			HistoryMessagesUsed: prep.historyUsed,
			Model:               llmResp.Model,
			Usage:               &usageCopy,
		}); err != nil {
			return nil, err
		}
	}

	return &ChatResponse{
		SessionID:           prep.sessionID,
		UserID:              prep.userID,
		Answer:              llmResp.Content,
		MemoriesUsed:        prep.memoriesUsed,
		HistoryMessagesUsed: prep.historyUsed,
		Model:               llmResp.Model,
		Usage:               llmResp.Usage,
	}, nil
}

func (s *Service) enqueueMemoryExtract(userID, message string) {
	select {
	case s.extractSem <- struct{}{}:
	default:
		return
	}
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		defer func() { <-s.extractSem }()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s.mem.TriggerExtract(ctx, userID, message)
	}()
}

func (s *Service) ListSessions(ctx context.Context, userID string, limit int) ([]store.Session, error) {
	if err := ValidateID("user_id", userID); err != nil {
		return nil, err
	}
	return s.store.ListSessions(ctx, userID, limit)
}

func (s *Service) ListSessionMessages(ctx context.Context, userID, sessionID string, limit int) ([]store.Message, error) {
	if err := ValidateID("user_id", userID); err != nil {
		return nil, err
	}
	if err := ValidateID("session_id", sessionID); err != nil {
		return nil, err
	}
	return s.store.ListSessionMessages(ctx, userID, sessionID, limit)
}

func (s *Service) DeleteSession(ctx context.Context, userID, sessionID string) (int64, error) {
	if err := ValidateID("user_id", userID); err != nil {
		return 0, err
	}
	if err := ValidateID("session_id", sessionID); err != nil {
		return 0, err
	}
	return s.store.DeleteSession(ctx, userID, sessionID)
}

func (s *Service) DeleteUserSessions(ctx context.Context, userID string) (int64, error) {
	if err := ValidateID("user_id", userID); err != nil {
		return 0, err
	}
	return s.store.DeleteUserSessions(ctx, userID)
}

func (s *Service) PingStore(ctx context.Context) error  { return s.store.Ping(ctx) }
func (s *Service) PingLLM(ctx context.Context) error    { return s.llm.Health(ctx) }
func (s *Service) PingMemory(ctx context.Context) error { return s.mem.Health(ctx) }

func (s *Service) WaitBackground(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		s.bgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func makeSessionTitle(firstMessage string) string {
	fields := strings.Fields(strings.TrimSpace(firstMessage))
	joined := strings.Join(fields, " ")
	runes := []rune(joined)
	if len(runes) > 64 {
		return string(runes[:64]) + "..."
	}
	if len(runes) == 0 {
		return "Yeni Sohbet"
	}
	return joined
}

func buildSystemPrompt(memories []memclient.MemoryItem) string {
	var sb strings.Builder
	sb.WriteString("Sen yerel ve gizlilik odaklı bir asistansın. Sohbet geçmişini dikkate alarak net, tutarlı ve yardımcı yanıtlar ver.")
	if len(memories) > 0 {
		sb.WriteString("\n\nBu kullanıcı hakkında bilinen kalıcı hafıza kayıtları (yalnızca ilgiliyse kullan, başka kullanıcılarla karıştırma):\n")
		for _, m := range memories {
			sb.WriteString("- [")
			sb.WriteString(m.Category)
			sb.WriteString("] ")
			sb.WriteString(m.Fact)
			sb.WriteByte('\n')
		}
	}
	return sb.String()
}
