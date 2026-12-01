package localapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/denmushi/agent-feishu-hub/internal/config"
	"github.com/denmushi/agent-feishu-hub/internal/model"
)

// ClientOptions controls how the CLI discovers and authenticates against the running local API server.
type ClientOptions struct {
	APIURL      string
	Token       string
	TokenFile   string
	RuntimeFile string
}

// Client invokes explicit Feishu bot actions via the running daemon's loopback HTTP API.
type Client struct {
	apiURL     string
	token      string
	httpClient *http.Client
}

// NewClient resolves the local API URL and Bearer token from explicit args, env vars, or runtime.json.
func NewClient(opts ClientOptions) (*Client, error) {
	apiURL := strings.TrimSpace(opts.APIURL)
	if apiURL == "" {
		apiURL = strings.TrimSpace(os.Getenv("AGENT_FEISHU_HUB_API_URL"))
	}
	token := strings.TrimSpace(opts.Token)
	if token == "" {
		token = strings.TrimSpace(os.Getenv("AGENT_FEISHU_HUB_TOKEN"))
	}
	tokenFile := strings.TrimSpace(opts.TokenFile)

	var rt RuntimeInfo
	runtimePath := strings.TrimSpace(opts.RuntimeFile)
	if runtimePath == "" {
		runtimePath = config.LocalAPIConfig{}.EffectiveRuntimeFile()
	}
	if raw, err := os.ReadFile(runtimePath); err == nil {
		_ = json.Unmarshal(raw, &rt)
	}

	if apiURL == "" {
		apiURL = strings.TrimSpace(rt.APIURL)
	}
	if apiURL == "" {
		return nil, fmt.Errorf("未找到运行中的 agent-feishu-hub 本地接口 (请确认服务已启动，或检查 %s / --api-url)", runtimePath)
	}
	apiURL = strings.TrimRight(apiURL, "/")
	u, err := url.Parse(apiURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !isLoopbackHost(u.Hostname()) {
		return nil, fmt.Errorf("local_api URL %q 必须为本地回环地址 (http://127.0.0.1:... / localhost)", apiURL)
	}

	if token == "" {
		if tokenFile == "" {
			tokenFile = strings.TrimSpace(rt.TokenFile)
		}
		if tokenFile != "" {
			if rawTok, rerr := os.ReadFile(tokenFile); rerr == nil {
				token = strings.TrimSpace(string(rawTok))
			}
		}
	}
	if token == "" {
		return nil, errors.New("未找到本地接口鉴权 Token（请传入 --token / AGENT_FEISHU_HUB_TOKEN 或确认 runtime.json 中的 token_file 可读）")
	}

	return &Client{
		apiURL:     apiURL,
		token:      token,
		httpClient: &http.Client{Timeout: 35 * time.Second},
	}, nil
}

// Execute submits a BotActionRequest to POST /v1/bot/action and returns the parsed result.
func (c *Client) Execute(ctx context.Context, req model.BotActionRequest) (model.BotActionResult, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return model.BotActionResult{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiURL+"/v1/bot/action", bytes.NewReader(payload))
	if err != nil {
		return model.BotActionResult{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return model.BotActionResult{}, fmt.Errorf("call local_api: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return model.BotActionResult{}, fmt.Errorf("read local_api response: %w", err)
	}

	var res model.BotActionResult
	if uerr := json.Unmarshal(raw, &res); uerr == nil && (res.OK || res.Error != "") {
		if !res.OK {
			return res, errors.New(res.Error)
		}
		return res, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return model.BotActionResult{}, fmt.Errorf("local_api HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return res, nil
}
