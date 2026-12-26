-- Zero-Egress Encrypted Chat History Schema (PostgreSQL)
-- Plaintext session titles and chat messages are NEVER stored in the database.
-- Each row is encrypted with AES-256-GCM using per-user & per-session AAD.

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
