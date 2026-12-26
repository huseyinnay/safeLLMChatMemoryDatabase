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

// Service coordinates encrypted chat history, long-term memory retrieval/extraction
// via safeLLMMemoryDatabase, and inference via safeLLm.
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
		return nil, errors.New("chat: safeLLm client is required")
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

// Chat executes a stateful multi-turn conversation turn:
// 1. Ensures session ownership for user_id (creating a new UUID v4 session if omitted).
// 2. Loads long-term user memories from safeLLMMemoryDatabase over memory.sock.
// 3. Loads recent encrypted turns of the session from local PostgreSQL.
// 4. Sends [system+memories] + [history] + [new user message] to safeLLm over api.sock.
// 5. Persists encrypted user & assistant messages.
// 6. Asynchronously triggers background fact extraction on safeLLMMemoryDatabase.
func (s *Service) Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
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

	// Fetch long-term memories (gracefully degrade to empty if memory service is temporarily unavailable).
	memCtx, memCancel := context.WithTimeout(ctx, 5*time.Second)
	memories, _ := s.mem.ListMemories(memCtx, userID, memoryLimit)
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

	llmResp, err := s.llm.Chat(ctx, safellm.ChatRequest{
		Messages:    messages,
		Temperature: req.Temperature,
		MaxTokens:   req.MaxTokens,
		Stream:      false,
	})
	if err != nil {
		return nil, fmt.Errorf("chat: llm inference failed: %w", err)
	}

	if _, err := s.store.AppendMessage(ctx, userID, sessionID, "user", message); err != nil {
		return nil, fmt.Errorf("chat: persist user message failed: %w", err)
	}
	if _, err := s.store.AppendMessage(ctx, userID, sessionID, "assistant", llmResp.Content); err != nil {
		return nil, fmt.Errorf("chat: persist assistant message failed: %w", err)
	}

	// Notify safeLLMMemoryDatabase in the background to learn any new personal facts.
	s.enqueueMemoryExtract(userID, message)

	return &ChatResponse{
		SessionID:           sessionID,
		UserID:              userID,
		Answer:              llmResp.Content,
		MemoriesUsed:        len(memories),
		HistoryMessagesUsed: len(history),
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
