package main

import (
	"context"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"safellm-chat/internal/chat"
	"safellm-chat/internal/crypto"
	"safellm-chat/internal/memclient"
	"safellm-chat/internal/netguard"
	"safellm-chat/internal/safellm"
	"safellm-chat/internal/server"
	"safellm-chat/internal/store"
)

func main() {
	apiTokenEnv := strings.TrimSpace(os.Getenv("CHAT_API_TOKEN"))
	_ = os.Unsetenv("CHAT_API_TOKEN")

	netguard.LockdownGoRuntime()
	if err := netguard.LockdownProcessMemory(); err != nil {
		fatal("process memory lockdown failed: %v", err)
	}

	var (
		listenAddr        = flag.String("listen", envOr("CHAT_LISTEN", "unix:///run/chat-api/chat.sock"), "Local listen address (unix:///path.sock or 127.0.0.1:port)")
		apiTokenFile      = flag.String("api-token-file", envOr("CHAT_API_TOKEN_FILE", ""), "Path to Bearer token file for chat API auth")
		encKeyFile        = flag.String("enc-key-file", envOr("CHAT_ENC_KEY_FILE", "/run/secrets/chat_enc_key"), "Path to 256-bit AES-GCM encryption key file")
		safeLLMSocket     = flag.String("safellm-socket", envOr("SAFELLM_SOCKET", "/run/safellm-api/api.sock"), "Path to safeLLMEngine Unix domain socket")
		safeLLMTokenFile  = flag.String("safellm-token-file", envOr("SAFELLM_TOKEN_FILE", "/run/secrets/safellm_api_token"), "Path to safeLLMEngine Bearer token file")
		memorySocket      = flag.String("memory-socket", envOr("MEMORY_SOCKET", "/run/memory-api/memory.sock"), "Path to safeLLMMemoryDatabase Unix domain socket")
		memoryTokenFile   = flag.String("memory-token-file", envOr("MEMORY_TOKEN_FILE", "/run/secrets/memory_api_token"), "Path to safeLLMMemoryDatabase Bearer token file")
		dbHost            = flag.String("db-host", envOr("DB_HOST", "postgres"), "Internal PostgreSQL host")
		dbPort            = flag.String("db-port", envOr("DB_PORT", "5432"), "Internal PostgreSQL port")
		dbUser            = flag.String("db-user", envOr("DB_USER", "chat_user"), "PostgreSQL username")
		dbName            = flag.String("db-name", envOr("DB_NAME", "chat_db"), "PostgreSQL database name")
		dbPasswordFile    = flag.String("db-password-file", envOr("DB_PASSWORD_FILE", "/run/secrets/chat_db_password"), "Path to PostgreSQL password secret file")
		requireZeroEgress = flag.Bool("require-zero-egress", envBool("REQUIRE_ZERO_EGRESS", true), "Refuse to start if a default outbound route exists in /proc/net/route")
		historyLimit      = flag.Int("history-limit", 20, "Default number of recent chat turns included in context")
		memoryLimit       = flag.Int("memory-limit", 15, "Default number of long-term memories injected from safeLLMMemoryDatabase")
	)
	flag.Parse()

	if *requireZeroEgress {
		audit, err := netguard.InspectNetworkIsolation()
		if err != nil {
			fatal("zero-egress route audit failed: %v", err)
		}
		if !audit.ZeroEgress {
			fatal("refusing to start: default outbound route detected (zero-egress policy violated)")
		}
	}

	endpoint, err := netguard.ValidateLocalEndpoint(*listenAddr)
	if err != nil {
		fatal("invalid --listen endpoint: %v", err)
	}

	encKey, err := crypto.LoadKeyFromFile(*encKeyFile)
	if err != nil {
		fatal("failed loading AES-256-GCM key: %v", err)
	}
	cipher, err := crypto.New(encKey)
	crypto.Wipe(encKey)
	if err != nil {
		fatal("failed initializing AES-256-GCM cipher: %v", err)
	}

	dbPass, err := readSecretString(*dbPasswordFile)
	if err != nil {
		fatal("failed loading PostgreSQL password secret: %v", err)
	}
	dsn := fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=disable",
		url.QueryEscape(*dbUser),
		url.QueryEscape(dbPass),
		*dbHost,
		*dbPort,
		url.PathEscape(*dbName),
	)

	safeLLMToken, err := safellm.LoadTokenFromFile(*safeLLMTokenFile)
	if err != nil {
		fatal("failed loading safeLLMEngine API token: %v", err)
	}
	llmClient, err := safellm.NewUnixClient(*safeLLMSocket, safeLLMToken, 3*time.Minute)
	if err != nil {
		fatal("failed initializing safeLLMEngine client: %v", err)
	}

	memoryToken, err := readSecretString(*memoryTokenFile)
	if err != nil {
		fatal("failed loading memory service API token: %v", err)
	}
	memClient, err := memclient.NewUnixClient(*memorySocket, memoryToken, 15*time.Second)
	if err != nil {
		fatal("failed initializing memory service client: %v", err)
	}

	var apiToken string
	if *apiTokenFile != "" {
		apiToken, err = readSecretString(*apiTokenFile)
		if err != nil {
			fatal("failed loading chat API token: %v", err)
		}
	} else if apiTokenEnv != "" {
		apiToken = apiTokenEnv
	}

	pgStore, err := connectPostgresWithRetry(dsn, cipher, 30*time.Second)
	if err != nil {
		fatal("failed connecting to internal PostgreSQL: %v", err)
	}
	defer pgStore.Close()

	chatSvc, err := chat.NewService(chat.Config{
		Store:               pgStore,
		LLM:                 llmClient,
		Memory:              memClient,
		DefaultHistoryLimit: *historyLimit,
		DefaultMemoryLimit:  *memoryLimit,
	})
	if err != nil {
		fatal("failed initializing chat service: %v", err)
	}

	srv, err := server.New(server.Config{
		Endpoint: endpoint,
		Service:  chatSvc,
		APIToken: apiToken,
	})
	if err != nil {
		fatal("failed initializing HTTP server: %v", err)
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	errCh := make(chan error, 1)
	go func() {
		fmt.Fprintf(os.Stderr, "[chatd] started | listen=%s://%s | encryption=AES-256-GCM | prompt_logging=DISABLED | zero_egress=%v\n",
			endpoint.Network, endpoint.Address, *requireZeroEgress)
		errCh <- srv.Start()
	}()

	select {
	case err := <-errCh:
		if err != nil {
			fatal("server exited with error: %v", err)
		}
	case sig := <-sigCh:
		fmt.Fprintf(os.Stderr, "[chatd] received signal %s; shutting down gracefully...\n", sig)
		shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		chatSvc.WaitBackground(shutCtx)
	}
}

func connectPostgresWithRetry(dsn string, c *crypto.Cipher, maxWait time.Duration) (*store.PostgresStore, error) {
	deadline := time.Now().Add(maxWait)
	var lastErr error
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		st, err := store.NewPostgresStore(ctx, dsn, c)
		cancel()
		if err == nil {
			return st, nil
		}
		lastErr = err
		if time.Now().After(deadline) {
			return nil, lastErr
		}
		time.Sleep(1 * time.Second)
	}
}

func readSecretString(path string) (string, error) {
	raw, err := crypto.ReadOwnerSecretFile(path)
	if err != nil {
		return "", err
	}
	defer crypto.Wipe(raw)
	val := strings.TrimSpace(string(raw))
	if val == "" {
		return "", fmt.Errorf("secret file %q is empty", path)
	}
	return val, nil
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "1", "true", "yes":
		return true
	case "0", "false", "no":
		return false
	default:
		return fallback
	}
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[chatd] FATAL: "+format+"\n", args...)
	os.Exit(1)
}
