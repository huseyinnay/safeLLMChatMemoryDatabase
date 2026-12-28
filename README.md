# safeLLMChatMemoryDatabase — Sıfır-Dış-Ağ (Zero-Egress) Şifreli Sohbet Geçmişi Servisi

`safeLLMChatMemoryDatabase`, çok turlu (multi-turn) sohbet oturumlarını (`chat_sessions`, `chat_messages`) **AES-256-GCM** ile şifreli olarak saklayan ve hem **`safeLLm`** (çıkarım motoru) hem **`safeLLMMemoryDatabase`** (kalıcı kişi hafızası) servislerine yalnızca yerel Unix soketleri üzerinden bağlanan sıfır-dış-ağ Go servisidir.

## 3 Katmanlı Mimari

1. **`safeLLm`** (`/home/admin/Masaüstü/safeLLm/run/api/api.sock`) — Yerel LLM çıkarım motoru.
2. **`safeLLMMemoryDatabase`** (`/home/admin/Masaüstü/safeLLMMemoryDatabase/run/api/memory.sock`) — Kalıcı kişi hafızası (`user_memories`).
3. **`safeLLMChatMemoryDatabase`** (`./run/api/chat.sock`) — Şifreli çok turlu sohbet geçmişi + her konuşmada uzun süreli hafızayı enjekte edip arka planda `memory.sock` üzerinden yeni kişisel bilgileri otomatik öğrenir.

## Başlatma

Önce `safeLLm` ve `safeLLMMemoryDatabase` servislerinin çalıştığından emin olun, ardından:

```bash
chmod +x ./up.sh
./up.sh
```

## API Kullanımı

### 1. Sağlık Kontrolü (`GET /v1/health`)
```bash
curl --unix-socket ./run/api/chat.sock \
  -H "Authorization: Bearer $(cat ./secrets/chat_api.token)" \
  http://localhost/v1/health
```

### 2. Yeni Sohbet Başlatma (`POST /v1/chat`, `session_id` otomatik üretilir)
```bash
curl --unix-socket ./run/api/chat.sock \
  -H "Authorization: Bearer $(cat ./secrets/chat_api.token)" \
  -H "Content-Type: application/json" \
  http://localhost/v1/chat \
  -d '{
    "user_id": "ali",
    "message": "Merhaba, benim adım Ali. Go ile mikroservis geliştiriyorum. Bana 3 maddelik bir performans kontrol listesi ver."
  }'
```

### 3. Aynı Oturumda Sohbete Devam Etme (`session_id` ile)
```bash
curl --unix-socket ./run/api/chat.sock \
  -H "Authorization: Bearer $(cat ./secrets/chat_api.token)" \
  -H "Content-Type: application/json" \
  http://localhost/v1/chat \
  -d '{
    "user_id": "ali",
    "session_id": "<ONCEKI_SESSION_ID>",
    "message": "Az önce verdiğin 2. maddeyi biraz daha detaylı açıklar mısın?"
  }'
```

### 3b. Anlık Kelime Akışlı Sohbet — SSE Streaming (`POST /v1/chat/stream`)
`meta` (oturum ve hafıza bilgisi), `delta` (üretilen her token parçası) ve `done` (bitiş ve kullanım istatistiği) olaylarını `text/event-stream` olarak anlık akıtır ve yanıt tamamlandığında şifreli olarak kaydeder:
```bash
curl -N --unix-socket ./run/api/chat.sock \
  -H "Authorization: Bearer $(cat ./secrets/chat_api.token)" \
  -H "Content-Type: application/json" \
  http://localhost/v1/chat/stream \
  -d '{
    "user_id": "ali",
    "message": "Go dilinde goroutine nedir, kısaca anlat."
  }'
```

### 4. Kullanıcının Oturumlarını ve Mesajlarını Listeleme
```bash
curl --unix-socket ./run/api/chat.sock \
  -H "Authorization: Bearer $(cat ./secrets/chat_api.token)" \
  http://localhost/v1/users/ali/sessions

curl --unix-socket ./run/api/chat.sock \
  -H "Authorization: Bearer $(cat ./secrets/chat_api.token)" \
  http://localhost/v1/users/ali/sessions/<SESSION_ID>/messages
```

### 5. Oturum veya Tüm Geçmişi Silme
```bash
# Tek oturumu sil
curl -X DELETE --unix-socket ./run/api/chat.sock \
  -H "Authorization: Bearer $(cat ./secrets/chat_api.token)" \
  http://localhost/v1/users/ali/sessions/<SESSION_ID>

# Kullanıcının tüm sohbet geçmişini sil
curl -X DELETE --unix-socket ./run/api/chat.sock \
  -H "Authorization: Bearer $(cat ./secrets/chat_api.token)" \
  http://localhost/v1/users/ali/sessions
```
