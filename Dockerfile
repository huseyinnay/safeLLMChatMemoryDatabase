# syntax=docker/dockerfile:1
# safeLLMChatMemoryDatabase — Sıfır üçüncü parti bağımlılıklı, statik, shell'siz (FROM scratch) Zero-Egress Sohbet Geçmişi Servisi

FROM golang:1.23-bookworm AS builder
WORKDIR /src

COPY go.mod ./
COPY cmd/ ./cmd/
COPY internal/ ./internal/

RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags="-s -w" -o /out/chatd ./cmd/chatd

FROM scratch
COPY --from=builder /out/chatd /chatd

USER 65532:65532
ENTRYPOINT ["/chatd"]
