package memclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"safellm-chat/internal/crypto"
)

// MemoryItem represents a long-term personal fact returned by safeLLMMemoryDatabase.
type MemoryItem struct {
	ID       int64  `json:"id"`
	Category string `json:"category"`
	Fact     string `json:"fact"`
}

// Client abstracts communication with safeLLMMemoryDatabase over its Unix socket.
type Client interface {
	Health(ctx context.Context) error
	ListMemories(ctx context.Context, userID string, limit int) ([]MemoryItem, error)
	SearchMemories(ctx context.Context, userID, query string, topK int) ([]MemoryItem, error)
	TriggerExtract(ctx context.Context, userID, message string) error
}

// UnixClient connects exclusively to safeLLMMemoryDatabase's memory.sock.
type UnixClient struct {
	token      string
	httpClient *http.Client
}

// NewUnixClient creates a memory-service client bound strictly to socketPath.
func NewUnixClient(socketPath, token string, timeout time.Duration) (*UnixClient, error) {
	socketPath = strings.TrimSpace(socketPath)
	if socketPath == "" {
		return nil, errors.New("memclient: socket path is required")
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}

	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
		MaxIdleConns:          8,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       60 * time.Second,
		DisableCompression:    true,
		ResponseHeaderTimeout: timeout,
	}

	return &UnixClient{
		token: strings.TrimSpace(token),
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   timeout,
		},
	}, nil
}

// Health pings safeLLMMemoryDatabase /v1/health over the Unix socket.
func (c *UnixClient) Health(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://memory.internal/v1/health", nil)
	if err != nil {
		return err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("memclient: health failed: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("memclient: health returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// ListMemories retrieves the user's long-term memories from safeLLMMemoryDatabase.
func (c *UnixClient) ListMemories(ctx context.Context, userID string, limit int) ([]MemoryItem, error) {
	if limit <= 0 {
		limit = 15
	}
	endpoint := fmt.Sprintf("http://memory.internal/v1/users/%s/memories?limit=%d", url.PathEscape(userID), limit)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("memclient: list memories failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, err
	}
	defer crypto.Wipe(body)

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("memclient: list memories returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		Memories []MemoryItem `json:"memories"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("memclient: invalid JSON response: %w", err)
	}
	return parsed.Memories, nil
}

// SearchMemories queries safeLLMMemoryDatabase's pgvector similarity search endpoint over memory.sock.
func (c *UnixClient) SearchMemories(ctx context.Context, userID, query string, topK int) ([]MemoryItem, error) {
	if topK <= 0 {
		topK = 15
	}
	reqBody := struct {
		Query string `json:"query"`
		TopK  int    `json:"top_k"`
	}{
		Query: query,
		TopK:  topK,
	}
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}
	defer crypto.Wipe(payload)

	endpoint := fmt.Sprintf("http://memory.internal/v1/users/%s/memories/search", url.PathEscape(userID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(payload))
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("memclient: search memories failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, err
	}
	defer crypto.Wipe(body)

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("memclient: search memories returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		Memories []MemoryItem `json:"memories"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("memclient: invalid search JSON response: %w", err)
	}
	return parsed.Memories, nil
}

// TriggerExtract asks safeLLMMemoryDatabase to asynchronously extract any personal facts from message.
func (c *UnixClient) TriggerExtract(ctx context.Context, userID, message string) error {
	payload, err := json.Marshal(map[string]string{"message": message})
	if err != nil {
		return err
	}
	defer crypto.Wipe(payload)

	endpoint := fmt.Sprintf("http://memory.internal/v1/users/%s/extract", url.PathEscape(userID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(payload))
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("memclient: extract request failed: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("memclient: extract returned HTTP %d", resp.StatusCode)
	}
	return nil
}
