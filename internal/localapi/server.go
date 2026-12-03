package localapi

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/denmushi/agent-feishu-hub/internal/config"
	"github.com/denmushi/agent-feishu-hub/internal/model"
)

const maxActionBodyBytes = 32 * 1024 * 1024

// RuntimeInfo is written to runtime.json so local CLI commands discover the active local API URL and token file.
type RuntimeInfo struct {
	APIURL    string `json:"api_url"`
	TokenFile string `json:"token_file"`
	Mode      string `json:"mode"`
	UpdatedAt int64  `json:"updated_at"`
}

// ActionHandler processes an explicit Feishu bot action submitted over the loopback HTTP API.
type ActionHandler func(context.Context, model.BotActionRequest) model.BotActionResult

// ServerConfig configures the loopback HTTP server for local CLI atomic bot tools.
type ServerConfig struct {
	Listen      string
	Token       string
	TokenFile   string
	RuntimeFile string
	Mode        string
	Handler     ActionHandler
	Logger      *slog.Logger
}

// Server exposes a loopback-only Bearer-authenticated HTTP API at /v1/bot/action.
type Server struct {
	cfg     ServerConfig
	token   string
	handler ActionHandler
	logger  *slog.Logger
	mux     *http.ServeMux

	mu     sync.RWMutex
	apiURL string
	ready  chan struct{}
}

// NewServer constructs and validates a loopback LocalAPI Server, creating/loading its token file if needed.
func NewServer(cfg ServerConfig) (*Server, error) {
	if strings.TrimSpace(cfg.Listen) == "" {
		cfg.Listen = config.DefaultLocalAPIListen
	}
	host, port, err := net.SplitHostPort(strings.TrimSpace(cfg.Listen))
	if err != nil || strings.TrimSpace(port) == "" {
		return nil, fmt.Errorf("invalid local_api listen %q", cfg.Listen)
	}
	if !isLoopbackHost(host) {
		return nil, fmt.Errorf("local_api listen %q must bind a loopback address", cfg.Listen)
	}
	if cfg.Handler == nil {
		return nil, errors.New("localapi server requires non-nil ActionHandler")
	}
	token, err := EnsureToken(cfg.Token, cfg.TokenFile)
	if err != nil {
		return nil, err
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	s := &Server{
		cfg:     cfg,
		token:   token,
		handler: cfg.Handler,
		logger:  logger,
		mux:     http.NewServeMux(),
		ready:   make(chan struct{}),
	}
	s.mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	s.mux.HandleFunc("/v1/bot/action", s.handleBotAction)
	return s, nil
}

// Ready returns a channel closed once the listener is bound and runtime metadata has been written.
func (s *Server) Ready() <-chan struct{} {
	return s.ready
}

// APIURL returns the bound base URL (available after Ready() closes).
func (s *Server) APIURL() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.apiURL
}

// Run binds the loopback TCP socket, writes runtime discovery metadata, and serves until ctx is canceled.
func (s *Server) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen local_api %q: %w", s.cfg.Listen, err)
	}
	apiURL := "http://" + ln.Addr().String()

	s.mu.Lock()
	s.apiURL = apiURL
	s.mu.Unlock()

	if strings.TrimSpace(s.cfg.RuntimeFile) != "" {
		if werr := writeRuntimeInfo(s.cfg.RuntimeFile, RuntimeInfo{
			APIURL:    apiURL,
			TokenFile: s.cfg.TokenFile,
			Mode:      s.cfg.Mode,
			UpdatedAt: time.Now().UnixMilli(),
		}); werr != nil {
			s.logger.WarnContext(ctx, "write_local_api_runtime_failed", "path", s.cfg.RuntimeFile, "error", werr)
		}
	}
	close(s.ready)

	httpSrv := &http.Server{
		Handler:           s.mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if serr := httpSrv.Serve(ln); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			errCh <- serr
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = httpSrv.Shutdown(shutCtx)
		cancel()
		return ctx.Err()
	case serr := <-errCh:
		return serr
	}
}

func (s *Server) handleBotAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(auth, "Bearer ") {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	gotToken := strings.TrimPrefix(auth, "Bearer ")
	if subtle.ConstantTimeCompare([]byte(gotToken), []byte(s.token)) != 1 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxActionBodyBytes+1))
	if err != nil {
		writeActionJSON(w, http.StatusBadRequest, model.BotActionResult{OK: false, Error: "read body failed"})
		return
	}
	if len(body) > maxActionBodyBytes {
		writeActionJSON(w, http.StatusRequestEntityTooLarge, model.BotActionResult{OK: false, Error: "request body too large"})
		return
	}

	var req model.BotActionRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeActionJSON(w, http.StatusBadRequest, model.BotActionResult{OK: false, Error: "invalid json: " + err.Error()})
		return
	}
	if strings.TrimSpace(string(req.Action)) == "" {
		writeActionJSON(w, http.StatusBadRequest, model.BotActionResult{OK: false, Error: "action is required"})
		return
	}

	res := s.handler(r.Context(), req)
	status := http.StatusOK
	if !res.OK {
		status = http.StatusUnprocessableEntity
	}
	writeActionJSON(w, status, res)
}

func writeActionJSON(w http.ResponseWriter, status int, res model.BotActionResult) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(res)
}

// EnsureToken returns explicit if non-empty, otherwise reads or initializes a random 256-bit hex token at tokenFile.
func EnsureToken(explicit, tokenFile string) (string, error) {
	if tok := strings.TrimSpace(explicit); tok != "" {
		return tok, nil
	}
	tokenFile = strings.TrimSpace(tokenFile)
	if tokenFile == "" {
		return "", errors.New("local_api token or token_file is required")
	}
	if raw, err := os.ReadFile(tokenFile); err == nil {
		if tok := strings.TrimSpace(string(raw)); tok != "" {
			return tok, nil
		}
	}
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate local_api token: %w", err)
	}
	tok := hex.EncodeToString(buf[:])
	if err := os.MkdirAll(filepath.Dir(tokenFile), 0o700); err != nil {
		return "", fmt.Errorf("create token dir: %w", err)
	}
	if err := os.WriteFile(tokenFile, []byte(tok+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("write token file: %w", err)
	}
	return tok, nil
}

func writeRuntimeInfo(path string, info RuntimeInfo) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func isLoopbackHost(host string) bool {
	h := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"))
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}
