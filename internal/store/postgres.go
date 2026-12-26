package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"safellm-chat/internal/crypto"
	"safellm-chat/internal/netguard"
	"safellm-chat/internal/pgwire"
)

// ErrForbidden is returned when a user attempts to access a session owned by another user.
var ErrForbidden = errors.New("store: session belongs to another user")

// Session represents a decrypted chat session belonging strictly to a single user.
type Session struct {
	ID        string    `json:"session_id"`
	UserID    string    `json:"user_id"`
	Title     string    `json:"title"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Message represents a single decrypted message turn inside a chat session.
type Message struct {
	ID        int64     `json:"id"`
	SessionID string    `json:"session_id"`
	UserID    string    `json:"user_id"`
	Role      string    `json:"role"`
	Content   string    `json:"content"`
	CreatedAt time.Time `json:"created_at"`
}

// Store defines user- and session-isolated encrypted chat storage operations.
type Store interface {
	EnsureSession(ctx context.Context, userID, sessionID, defaultTitle string) error
	AppendMessage(ctx context.Context, userID, sessionID, role, content string) (int64, error)
	RecentMessages(ctx context.Context, userID, sessionID string, limit int) ([]Message, error)
	ListSessions(ctx context.Context, userID string, limit int) ([]Session, error)
	ListSessionMessages(ctx context.Context, userID, sessionID string, limit int) ([]Message, error)
	DeleteSession(ctx context.Context, userID, sessionID string) (int64, error)
	DeleteUserSessions(ctx context.Context, userID string) (int64, error)
	Ping(ctx context.Context) error
	Close()
}

// PostgresStore persists AES-256-GCM encrypted chat sessions and messages in PostgreSQL
// using the stdlib-only pgwire client (zero third-party Go dependencies).
type PostgresStore struct {
	pool   *pgwire.Pool
	cipher *crypto.Cipher
}

// NewPostgresStore connects to the internal PostgreSQL container via PrivateOnlyDialContext.
func NewPostgresStore(ctx context.Context, dsn string, c *crypto.Cipher) (*PostgresStore, error) {
	if c == nil {
		return nil, errors.New("store: cipher is required")
	}
	cfg, err := pgwire.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("store: invalid database DSN: %w", err)
	}
	cfg.MaxConns = 16
	cfg.DialFunc = netguard.PrivateOnlyDialContext

	pool, err := pgwire.NewPool(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("store: pool creation failed: %w", err)
	}

	s := &PostgresStore{pool: pool, cipher: c}
	if err := s.EnsureSchema(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("store: schema initialization failed: %w", err)
	}
	return s, nil
}

// EnsureSchema idempotently initializes chat_sessions and chat_messages tables.
func (s *PostgresStore) EnsureSchema(ctx context.Context) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS chat_sessions (
    id               TEXT        PRIMARY KEY,
    user_id          TEXT        NOT NULL,
    title_ciphertext BYTEA       NOT NULL,
    title_nonce      BYTEA       NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_chat_sessions_user_updated
    ON chat_sessions (user_id, updated_at DESC);

CREATE TABLE IF NOT EXISTS chat_messages (
    id          BIGSERIAL   PRIMARY KEY,
    session_id  TEXT        NOT NULL REFERENCES chat_sessions(id) ON DELETE CASCADE,
    user_id     TEXT        NOT NULL,
    role        TEXT        NOT NULL CHECK (role IN ('user', 'assistant')),
    ciphertext  BYTEA       NOT NULL,
    nonce       BYTEA       NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_chat_messages_user_session_id
    ON chat_messages (user_id, session_id, id ASC);
`
	_, err := s.pool.ExecSimple(ctx, ddl)
	return err
}

func (s *PostgresStore) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }
func (s *PostgresStore) Close()                         { s.pool.Close() }

func sessionTitleAAD(userID, sessionID string) string {
	return "chat_sessions:v1:" + userID + ":" + sessionID
}

func messageAAD(userID, sessionID, role string) string {
	return "chat_messages:v1:" + userID + ":" + sessionID + ":" + role
}

// EnsureSession creates the session if it does not exist, or verifies it belongs to userID.
func (s *PostgresStore) EnsureSession(ctx context.Context, userID, sessionID, defaultTitle string) error {
	row, err := s.pool.QueryRow(ctx, `SELECT user_id FROM chat_sessions WHERE id = $1`, sessionID)
	if err == nil {
		if string(row[0]) != userID {
			return ErrForbidden
		}
		return nil
	}
	if !errors.Is(err, pgwire.ErrNoRows) {
		return fmt.Errorf("store: lookup session failed: %w", err)
	}

	ct, nonce, err := s.cipher.Encrypt(sessionTitleAAD(userID, sessionID), defaultTitle)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `
INSERT INTO chat_sessions (id, user_id, title_ciphertext, title_nonce, created_at, updated_at)
VALUES ($1, $2, $3, $4, NOW(), NOW())
ON CONFLICT (id) DO NOTHING
`, sessionID, userID, ct, nonce)
	if err != nil {
		return fmt.Errorf("store: create session failed: %w", err)
	}

	// Re-verify ownership in case of concurrent creation with the same session_id.
	row, err = s.pool.QueryRow(ctx, `SELECT user_id FROM chat_sessions WHERE id = $1`, sessionID)
	if err != nil {
		return fmt.Errorf("store: verify session ownership failed: %w", err)
	}
	if string(row[0]) != userID {
		return ErrForbidden
	}
	return nil
}

// AppendMessage encrypts and stores a single chat turn and bumps the session's updated_at.
func (s *PostgresStore) AppendMessage(ctx context.Context, userID, sessionID, role, content string) (int64, error) {
	ct, nonce, err := s.cipher.Encrypt(messageAAD(userID, sessionID, role), content)
	if err != nil {
		return 0, err
	}

	row, err := s.pool.QueryRow(ctx, `
INSERT INTO chat_messages (session_id, user_id, role, ciphertext, nonce, created_at)
VALUES ($1, $2, $3, $4, $5, NOW())
RETURNING id
`, sessionID, userID, role, ct, nonce)
	if err != nil {
		return 0, fmt.Errorf("store: append message failed: %w", err)
	}
	id, err := strconv.ParseInt(string(row[0]), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("store: parse message id failed: %w", err)
	}

	_, _ = s.pool.Exec(ctx, `UPDATE chat_sessions SET updated_at = NOW() WHERE id = $1 AND user_id = $2`, sessionID, userID)
	return id, nil
}

// RecentMessages returns up to limit most recent messages for (userID, sessionID) in chronological order (ASC).
func (s *PostgresStore) RecentMessages(ctx context.Context, userID, sessionID string, limit int) ([]Message, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}

	const q = `
SELECT id, role, ciphertext, nonce, created_at
FROM (
    SELECT id, role, ciphertext, nonce, created_at
    FROM chat_messages
    WHERE user_id = $1 AND session_id = $2
    ORDER BY id DESC
    LIMIT $3
) sub
ORDER BY id ASC
`
	rows, err := s.pool.Query(ctx, q, userID, sessionID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: query recent messages failed: %w", err)
	}

	out := make([]Message, 0, len(rows))
	for _, r := range rows {
		if len(r) < 5 {
			return nil, errors.New("store: unexpected column count")
		}
		id, err := strconv.ParseInt(string(r[0]), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("store: parse id failed: %w", err)
		}
		role := string(r[1])
		ct, err := pgwire.DecodeBytea(r[2])
		if err != nil {
			return nil, fmt.Errorf("store: decode ciphertext failed: %w", err)
		}
		nonce, err := pgwire.DecodeBytea(r[3])
		if err != nil {
			return nil, fmt.Errorf("store: decode nonce failed: %w", err)
		}
		createdAt, err := pgwire.ParseTimestamptz(r[4])
		if err != nil {
			return nil, err
		}
		content, err := s.cipher.Decrypt(messageAAD(userID, sessionID, role), ct, nonce)
		if err != nil {
			return nil, fmt.Errorf("store: decrypt message id=%d failed: %w", id, err)
		}
		out = append(out, Message{
			ID:        id,
			SessionID: sessionID,
			UserID:    userID,
			Role:      role,
			Content:   content,
			CreatedAt: createdAt,
		})
	}
	return out, nil
}

// ListSessions returns a user's sessions ordered by most recently active.
func (s *PostgresStore) ListSessions(ctx context.Context, userID string, limit int) ([]Session, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	rows, err := s.pool.Query(ctx, `
SELECT id, title_ciphertext, title_nonce, created_at, updated_at
FROM chat_sessions
WHERE user_id = $1
ORDER BY updated_at DESC
LIMIT $2
`, userID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list sessions failed: %w", err)
	}

	out := make([]Session, 0, len(rows))
	for _, r := range rows {
		if len(r) < 5 {
			return nil, errors.New("store: unexpected column count")
		}
		id := string(r[0])
		ct, err := pgwire.DecodeBytea(r[1])
		if err != nil {
			return nil, fmt.Errorf("store: decode title ciphertext failed: %w", err)
		}
		nonce, err := pgwire.DecodeBytea(r[2])
		if err != nil {
			return nil, fmt.Errorf("store: decode title nonce failed: %w", err)
		}
		createdAt, err := pgwire.ParseTimestamptz(r[3])
		if err != nil {
			return nil, err
		}
		updatedAt, err := pgwire.ParseTimestamptz(r[4])
		if err != nil {
			return nil, err
		}
		title, err := s.cipher.Decrypt(sessionTitleAAD(userID, id), ct, nonce)
		if err != nil {
			return nil, fmt.Errorf("store: decrypt session title failed: %w", err)
		}
		out = append(out, Session{
			ID:        id,
			UserID:    userID,
			Title:     title,
			CreatedAt: createdAt,
			UpdatedAt: updatedAt,
		})
	}
	return out, nil
}

// ListSessionMessages returns decrypted messages of a session strictly belonging to userID.
func (s *PostgresStore) ListSessionMessages(ctx context.Context, userID, sessionID string, limit int) ([]Message, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	return s.RecentMessages(ctx, userID, sessionID, limit)
}

// DeleteSession deletes one session (and cascades its messages) only if it belongs to userID.
func (s *PostgresStore) DeleteSession(ctx context.Context, userID, sessionID string) (int64, error) {
	n, err := s.pool.Exec(ctx, `DELETE FROM chat_sessions WHERE id = $1 AND user_id = $2`, sessionID, userID)
	if err != nil {
		return 0, fmt.Errorf("store: delete session failed: %w", err)
	}
	return n, nil
}

// DeleteUserSessions deletes all sessions (and cascades all messages) belonging to userID.
func (s *PostgresStore) DeleteUserSessions(ctx context.Context, userID string) (int64, error) {
	n, err := s.pool.Exec(ctx, `DELETE FROM chat_sessions WHERE user_id = $1`, userID)
	if err != nil {
		return 0, fmt.Errorf("store: delete user sessions failed: %w", err)
	}
	return n, nil
}
