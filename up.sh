#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SECRETS_DIR="$ROOT_DIR/secrets"
export SAFELLM_DIR="${SAFELLM_DIR:-$(cd "$ROOT_DIR/../safeLLMEngine" && pwd)}"
export MEMORY_SERVICE_DIR="${MEMORY_SERVICE_DIR:-$(cd "$ROOT_DIR/../safeLLMMemoryDatabase" && pwd)}"
SAFELLM_TOKEN="$SAFELLM_DIR/deploy/api.token"
MEMORY_TOKEN="$MEMORY_SERVICE_DIR/secrets/memory_api.token"

if [ ! -f "$SAFELLM_TOKEN" ]; then
  echo "[safeLLMChat] HATA: safeLLMEngine API token bulunamadı: $SAFELLM_TOKEN" >&2
  echo "[safeLLMChat] Önce safeLLMEngine servisini başlatın." >&2
  exit 1
fi
if [ ! -f "$MEMORY_TOKEN" ]; then
  echo "[safeLLMChat] HATA: safeLLMMemoryDatabase API token bulunamadı: $MEMORY_TOKEN" >&2
  echo "[safeLLMChat] Önce safeLLMMemoryDatabase servisini başlatın." >&2
  exit 1
fi

export CHAT_UID="$(id -u)"
export CHAT_GID="$(id -g)"

mkdir -p "$ROOT_DIR/run/api" "$SECRETS_DIR"
chmod 700 "$ROOT_DIR/run/api" "$SECRETS_DIR"

umask 077

if [ ! -f "$SECRETS_DIR/chat_db_password.txt" ]; then
  openssl rand -hex 32 > "$SECRETS_DIR/chat_db_password.txt"
  chmod 600 "$SECRETS_DIR/chat_db_password.txt"
  echo "[safeLLMChat] Yeni PostgreSQL parolası oluşturuldu (0600): $SECRETS_DIR/chat_db_password.txt"
fi

if [ ! -f "$SECRETS_DIR/chat_enc.key" ]; then
  openssl rand -hex 32 > "$SECRETS_DIR/chat_enc.key"
  chmod 600 "$SECRETS_DIR/chat_enc.key"
  echo "[safeLLMChat] Yeni AES-256-GCM şifreleme anahtarı oluşturuldu (0600): $SECRETS_DIR/chat_enc.key"
fi

if [ ! -f "$SECRETS_DIR/chat_api.token" ]; then
  openssl rand -hex 32 > "$SECRETS_DIR/chat_api.token"
  chmod 600 "$SECRETS_DIR/chat_api.token"
  echo "[safeLLMChat] Yeni Chat API Bearer token oluşturuldu (0600): $SECRETS_DIR/chat_api.token"
fi

echo "[safeLLMChat] Zero-egress (internal: true) PostgreSQL + Go sohbet geçmişi servisi başlatılıyor..."
exec docker compose -f "$ROOT_DIR/docker-compose.yml" up -d --build "$@"
