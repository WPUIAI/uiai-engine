package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/config"
	"github.com/WPUIAI/uiai-engine/internal/httpboundary"
)

// DefaultAITimeout is applied when the caller's context has no deadline.
const DefaultAITimeout = 60 * time.Second

type Response struct {
	Content      string  `json:"content"`
	Model        string  `json:"model"`
	InputTokens  int     `json:"inputTokens"`
	OutputTokens int     `json:"outputTokens"`
	CostUSD      float64 `json:"costUSD"`
}

type Request struct {
	Provider    string  `json:"provider"`
	Model       string  `json:"model"`
	Prompt      string  `json:"prompt"`
	MaxTokens   int     `json:"maxTokens,omitempty"`
	Temperature float64 `json:"temperature,omitempty"`
	ImageBase64 string  `json:"imageBase64,omitempty"`
	ImageType   string  `json:"imageType,omitempty"` // image/jpeg, image/png
}

var modelCosts = map[string][2]float64{
	// Anthropic
	"claude-sonnet-4-20250514":   {0.000003, 0.000015},
	"claude-opus-4-20250514":     {0.000015, 0.000075},
	"claude-3-5-sonnet-20241022": {0.000003, 0.000015},
	// OpenAI
	"gpt-4o":               {0.0000025, 0.00001},
	"gpt-4o-mini":          {0.00000015, 0.0000006},
	"gpt-4-turbo":          {0.00001, 0.00003},
	"gpt-4-vision-preview": {0.00001, 0.00003}, // GPT-4 Vision
	"o1":                   {0.000015, 0.00006},
	"o1-mini":              {0.000003, 0.000012},
	// OpenRouter passthrough — costs come from OpenRouter pricing
	"anthropic/claude-sonnet-4": {0.000003, 0.000015},
	"anthropic/claude-opus-4":   {0.000015, 0.000075},
	"google/gemini-2.0-flash":   {0.0000001, 0.0000004},
	"meta-llama/llama-3.1-405b": {0.000003, 0.000003},
	// Fireworks
	"accounts/fireworks/models/llama-v3p1-405b-instruct": {0.000003, 0.000003},
	"accounts/fireworks/models/llama-v3p1-70b-instruct":  {0.0000009, 0.0000009},
	"accounts/fireworks/models/llama-v3p1-8b-instruct":   {0.0000002, 0.0000002},
	"accounts/fireworks/models/qwen2p5-72b-instruct":     {0.0000009, 0.0000009},
	// Kimi (Moonshot)
	"moonshot-v1-128k": {0.00006, 0.00006},
	"moonshot-v1-32k":  {0.000024, 0.000024},
	"moonshot-v1-8k":   {0.000012, 0.000012},
	// Qwen (Alibaba DashScope)
	"qwen-max":     {0.000016, 0.000016},
	"qwen-plus":    {0.000004, 0.000012},
	"qwen-turbo":   {0.000002, 0.000006},
	"qwen-vl-max":  {0.00001, 0.00001},
	"qwen-vl-plus": {0.000008, 0.000008},
}

type aiKeys struct {
	Anthropic  redactedString
	OpenAI     redactedString
	OpenRouter redactedString
	Fireworks  redactedString
	Kimi       redactedString
	MiniMax    redactedString
	Qwen       redactedString
	fetchedAt  time.Time
}

// ProviderModel describes an available model from WP settings.
type ProviderModel struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Provider string `json:"provider"`
	Default  bool   `json:"default,omitempty"`
}

type Provider struct {
	cfg       *config.Config
	keys      aiKeys
	keysMu    sync.RWMutex
	keysTTL   time.Duration
	keysEpoch uint64           // guarded by keysMu; invalidation fences in-flight refreshes
	now       func() time.Time // immutable after construction; injectable in tests
	client    *http.Client
	models    []ProviderModel // populated from WP settings
	modelsMu  sync.RWMutex

	// #348: WP-authority ("cloud") status for offline-first visibility. Guarded
	// by authorityMu; never held while acquiring keysMu (ordering is one-way).
	authorityMu       sync.Mutex
	authorityState    string // pending|reachable|degraded|unreachable|skipped
	authorityLastSync time.Time
	authorityLastCode int // last HTTP status seen from ai-settings (0 = none)
}

// AvailableModels returns the model list built from WP settings.
// Returns empty slice if settings haven't been fetched yet.
func (p *Provider) AvailableModels() []ProviderModel {
	p.modelsMu.RLock()
	defer p.modelsMu.RUnlock()
	return p.models
}

// AuthorityBootstrapTimeout (#348) bounds the background startup authority
// fetch so a dark WP cloud can never delay engine boot. The first AI call
// lazily retries via ensureKeysContext if this fetch has not landed yet.
const AuthorityBootstrapTimeout = 3 * time.Second

func NewProvider(cfg *config.Config) *Provider {
	prov := &Provider{
		cfg:            cfg,
		keysTTL:        time.Duration(cfg.WordPress.CacheTTL) * time.Second,
		client:         &http.Client{Timeout: 120 * time.Second},
		authorityState: "pending",
	}
	// #348 offline-first startup: never block engine boot on the WP authority.
	// This used to call ensureKeys() synchronously with a 120s client, so a
	// blackholed wpuiai.com delayed /health and the first session by tens of
	// seconds. Now offline_first skips the round-trip entirely; otherwise the
	// fetch runs in the background with a bounded budget, and the first AI call
	// lazily retries if it has not landed yet.
	if cfg.WordPress.OfflineFirst {
		prov.setAuthority("skipped", 0)
		log.Printf("[ai] offline_first=true: skipping WP-authority round-trips; using local/env credentials")
	} else {
		go prov.bootstrapAuthority()
	}
	return prov
}

// bootstrapAuthority performs the startup ai-settings fetch in the background
// with a bounded budget (#348); it never blocks boot.
func (p *Provider) bootstrapAuthority() {
	ctx, cancel := context.WithTimeout(context.Background(), AuthorityBootstrapTimeout)
	defer cancel()
	if err := p.ensureKeysContext(ctx); err != nil {
		p.setAuthority("unreachable", 0)
		log.Printf("[ai] WARNING: startup WP-settings fetch failed: %v — using env/local credentials; will retry on first AI call", err)
		return
	}
	log.Printf("[ai] startup WP-settings fetch completed (authority state: %s)", p.getAuthorityState())
}

func (p *Provider) setAuthority(state string, code int) {
	p.authorityMu.Lock()
	defer p.authorityMu.Unlock()
	p.authorityState = state
	p.authorityLastCode = code
	if state == "reachable" {
		p.authorityLastSync = p.credentialTime()
	}
}

func (p *Provider) getAuthorityState() string {
	p.authorityMu.Lock()
	defer p.authorityMu.Unlock()
	return p.authorityState
}

// AuthorityStatus reports WP-authority reachability for /health (#348) so an
// operator can tell a degraded engine from a healthy one at a glance.
func (p *Provider) AuthorityStatus() map[string]any {
	p.authorityMu.Lock()
	state, code, lastSync := p.authorityState, p.authorityLastCode, p.authorityLastSync
	p.authorityMu.Unlock()
	out := map[string]any{
		"offline_first": p.cfg.WordPress.OfflineFirst,
		"state":         state,
		"last_status":   code,
		"url":           p.cfg.RESTURL("ai-settings"),
	}
	if !lastSync.IsZero() {
		out["last_sync"] = lastSync.UTC().Format(time.RFC3339)
	}
	return out
}

func (p *Provider) Complete(ctx context.Context, req Request) (*Response, error) {
	// Apply default deadline if caller didn't set one
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultAITimeout)
		defer cancel()
	}

	if err := p.ensureKeysContext(ctx); err != nil {
		return nil, fmt.Errorf("fetch AI keys: %w", err)
	}

	if req.MaxTokens == 0 {
		req.MaxTokens = 4096
	}
	if req.Temperature == 0 {
		req.Temperature = 0.7
	}
	p.keysMu.RLock()
	if req.Model == "" {
		req.Model = p.cfg.AI.DefaultModel
	}
	if req.Provider == "" {
		req.Provider = p.cfg.AI.DefaultProvider
	}
	p.keysMu.RUnlock()
	if req.Provider == "" {
		return nil, fmt.Errorf("no AI provider configured — set default_provider in WP Settings or UIAI_DEFAULT_PROVIDER env")
	}
	if req.Model == "" {
		return nil, fmt.Errorf("no AI model configured — set default_model in WP Settings or UIAI_DEFAULT_MODEL env")
	}

	// Try the primary provider first
	resp, err := p.completeOnce(ctx, req)
	if err == nil {
		return resp, nil
	}

	// Only failover on retryable errors (5xx, 429, timeout, connection)
	if !isRetryableError(err) {
		return nil, err
	}

	// Build failover chain from configured providers (skip the one that just failed)
	fallbacks := p.buildFallbackChain(req.Provider)
	if len(fallbacks) == 0 {
		return nil, err // no fallbacks configured
	}

	for i, fb := range fallbacks {
		log.Printf("[ai] %s failed (%v), failing over to %s (attempt %d/%d)",
			req.Provider, summarizeError(err), fb.provider, i+1, len(fallbacks))

		fbReq := req
		fbReq.Provider = fb.provider
		fbReq.Model = fb.model

		// Short backoff between retries
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("failover aborted (context cancelled): %w", ctx.Err())
		case <-time.After(time.Duration(500*(i+1)) * time.Millisecond):
		}

		resp, err = p.completeOnce(ctx, fbReq)
		if err == nil {
			log.Printf("[ai] failover to %s succeeded (model: %s)", fb.provider, fb.model)
			return resp, nil
		}
		if !isRetryableError(err) {
			return nil, err
		}
	}

	return nil, fmt.Errorf("all providers failed, last error: %w", err)
}

// completeOnce makes a single attempt to the specified provider.
func (p *Provider) completeOnce(ctx context.Context, req Request) (*Response, error) {
	switch req.Provider {
	case "anthropic", "kimi":
		return p.anthropicComplete(ctx, req)
	case "openai", "openrouter", "fireworks", "minimax", "qwen":
		return p.openaiComplete(ctx, req)
	default:
		return nil, fmt.Errorf("unknown provider %q", req.Provider)
	}
}

// fallbackProvider pairs a provider name with its configured model.
type fallbackProvider struct {
	provider string
	model    string
}

// buildFallbackChain returns providers to try after the primary fails.
// Only includes providers that have API keys configured.
func (p *Provider) buildFallbackChain(skipProvider string) []fallbackProvider {
	p.keysMu.RLock()
	defer p.keysMu.RUnlock()

	type candidate struct {
		provider string
		key      redactedString
		model    string
	}
	// Priority: subscribed/direct providers only. OpenRouter intentionally excluded from automatic fallback.
	all := []candidate{
		{"minimax", p.keys.MiniMax, "MiniMax-M2.5"},
		{"kimi", p.keys.Kimi, "kimi-k2.5"},
		{"anthropic", p.keys.Anthropic, "claude-sonnet-4-20250514"},
		{"openai", p.keys.OpenAI, "gpt-4o"},
		{"fireworks", p.keys.Fireworks, "accounts/fireworks/models/llama-v3p1-70b-instruct"},
	}

	var chain []fallbackProvider
	for _, c := range all {
		if c.provider == skipProvider || len(c.key) == 0 {
			continue
		}
		chain = append(chain, fallbackProvider{provider: c.provider, model: c.model})
		if len(chain) >= 2 { // max 2 fallbacks
			break
		}
	}
	return chain
}

// summarizeError returns a short version of the error for logging.
func summarizeError(err error) string {
	s := err.Error()
	if len(s) > 80 {
		return s[:80] + "..."
	}
	return s
}

func (p *Provider) anthropicComplete(ctx context.Context, req Request) (*Response, error) {
	p.keysMu.RLock()
	var key redactedString
	var apiURL, providerName string
	switch req.Provider {
	case "minimax":
		key = p.keys.MiniMax
		apiURL = p.cfg.AI.Providers["minimax"].APIURL
		providerName = "minimax"
		if apiURL == "" {
			apiURL = "https://api.minimax.io/anthropic/v1/messages"
		}
	case "kimi":
		key = p.keys.Kimi
		apiURL = p.cfg.AI.Providers["kimi"].APIURL
		providerName = "kimi"
		if apiURL == "" {
			apiURL = "https://api.kimi.com/coding/v1/messages"
		}
	default:
		key = p.keys.Anthropic
		apiURL = p.cfg.AI.Providers["anthropic"].APIURL
		providerName = "anthropic"
		if apiURL == "" {
			apiURL = "https://api.anthropic.com/v1/messages"
		}
	}
	key = key.clone()
	p.keysMu.RUnlock()
	defer key.wipe()
	if len(key) == 0 {
		return nil, fmt.Errorf("%s API key not configured", providerName)
	}

	var content any
	if req.ImageBase64 != "" {
		mediaType := req.ImageType
		if mediaType == "" {
			mediaType = "image/jpeg"
		}
		content = []map[string]any{
			{"type": "image", "source": map[string]any{"type": "base64", "media_type": mediaType, "data": req.ImageBase64}},
			{"type": "text", "text": req.Prompt},
		}
	} else {
		content = req.Prompt
	}

	body := map[string]any{
		"model":       req.Model,
		"max_tokens":  req.MaxTokens,
		"temperature": req.Temperature,
		"messages":    []map[string]any{{"role": "user", "content": content}},
	}
	b, _ := json.Marshal(body)

	httpReq, err := newProviderRequest(ctx, providerName, apiURL, b)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("x-api-key", key.value())
	httpReq.Header.Set("anthropic-version", "2023-06-01")

	resp, err := p.doProviderRequest(providerName, httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, providerHTTPFailure(providerName, resp.StatusCode)
	}

	var data struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := decodeProviderResponse(providerName, resp.Body, &data); err != nil {
		return nil, err
	}

	var textBlocks []string
	for _, block := range data.Content {
		if block.Type == "text" || block.Type == "" {
			textBlocks = append(textBlocks, block.Text)
		}
	}
	text, err := providerResponseText(providerName, strings.Join(textBlocks, ""))
	if err != nil {
		return nil, err
	}
	cost := calcCost(req.Model, data.Usage.InputTokens, data.Usage.OutputTokens)

	return &Response{
		Content:      text,
		Model:        req.Model,
		InputTokens:  data.Usage.InputTokens,
		OutputTokens: data.Usage.OutputTokens,
		CostUSD:      cost,
	}, nil
}

// providerAllowsEmptyKey reports whether an OpenAI-compatible provider may
// run without a credential. Two portable paths, both keyless-by-design:
//
//  1. The provider is explicitly marked `local: true` in config — the
//     operator's declaration that this endpoint needs no key.
//  2. The endpoint's host is a loopback address (127.0.0.0/8, ::1, or
//     "localhost") — self-hosted inference servers (llama.cpp, vLLM, Ollama)
//     on the same box accept unauthenticated requests, and requiring a
//     fabricated key there is pure friction.
//
// Remote hosts still require a credential even when `local` is unset, so a
// typo'd URL can never silently drop authentication.
func (p *Provider) providerAllowsEmptyKey(providerName, baseURL string) bool {
	if cfg, ok := p.cfg.AI.Providers[providerName]; ok && cfg.Local {
		return true
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (p *Provider) openaiComplete(ctx context.Context, req Request) (*Response, error) {
	p.keysMu.RLock()
	var key redactedString
	var baseURL string
	switch req.Provider {
	case "openrouter":
		key = p.keys.OpenRouter
		baseURL = p.cfg.AI.Providers["openrouter"].APIURL
	case "fireworks":
		key = p.keys.Fireworks
		baseURL = p.cfg.AI.Providers["fireworks"].APIURL
	case "kimi":
		key = p.keys.Kimi
		baseURL = p.cfg.AI.Providers["kimi"].APIURL
		if baseURL == "" {
			baseURL = "https://api.moonshot.cn/v1"
		}
	case "minimax":
		key = p.keys.MiniMax
		baseURL = p.cfg.AI.Providers["minimax"].APIURL
		if baseURL == "" {
			baseURL = "https://api.minimax.io/v1"
		}
	case "qwen":
		key = p.keys.Qwen
		baseURL = p.cfg.AI.Providers["qwen"].APIURL
		if baseURL == "" {
			baseURL = "https://dashscope.aliyuncs.com/compatible-mode/v1"
		}
	default:
		key = p.keys.OpenAI
		baseURL = p.cfg.AI.Providers["openai"].APIURL
	}
	key = key.clone()
	p.keysMu.RUnlock()
	defer key.wipe()
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	if len(key) == 0 && !p.providerAllowsEmptyKey(req.Provider, baseURL) {
		return nil, fmt.Errorf("%s API key not configured (supply a credential, or point api_url at a loopback host / set local: true for keyless endpoints such as llama.cpp, vLLM, or Ollama)", req.Provider)
	}

	if req.Provider == "minimax" && req.ImageBase64 != "" {
		if resp, err := p.minimaxCodingPlanVisionComplete(ctx, key.value(), baseURL, req); err == nil {
			return resp, nil
		} else {
			log.Printf("[ai] minimax coding-plan vision path failed, falling back to text API: %v", summarizeError(err))
		}
	}

	var msgContent any
	if req.ImageBase64 != "" {
		mediaType := req.ImageType
		if mediaType == "" {
			mediaType = "image/jpeg"
		}
		msgContent = []map[string]any{
			{"type": "text", "text": req.Prompt},
			{"type": "image_url", "image_url": map[string]string{"url": fmt.Sprintf("data:%s;base64,%s", mediaType, req.ImageBase64)}},
		}
	} else {
		msgContent = req.Prompt
	}

	messages := []map[string]any{{"role": "user", "content": msgContent}}
	if req.Provider == "openrouter" {
		messages = append([]map[string]any{{"role": "system", "content": "You must respond with ONLY valid JSON. No markdown, no explanations."}}, messages...)
	}

	body := map[string]any{
		"model":       req.Model,
		"max_tokens":  req.MaxTokens,
		"temperature": req.Temperature,
		"messages":    messages,
	}
	b, _ := json.Marshal(body)

	endpoint := baseURL + "/chat/completions"
	if req.Provider == "minimax" {
		endpoint = baseURL + "/text/chatcompletion_v2"
	}

	httpReq, err := newProviderRequest(ctx, req.Provider, endpoint, b)
	if err != nil {
		return nil, err
	}
	if len(key) > 0 {
		httpReq.Header.Set("Authorization", "Bearer "+key.value())
	}
	if req.Provider == "openrouter" {
		httpReq.Header.Set("HTTP-Referer", "https://wpuiai.com")
		httpReq.Header.Set("X-Title", "WPUIAI AI Cloud")
	}

	resp, err := p.doProviderRequest(req.Provider, httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, providerHTTPFailure(req.Provider, resp.StatusCode)
	}

	var data struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
		BaseResp struct {
			StatusCode int    `json:"status_code"`
			StatusMsg  string `json:"status_msg"`
		} `json:"base_resp"`
	}
	if err := decodeProviderResponse(req.Provider, resp.Body, &data); err != nil {
		return nil, err
	}
	if data.BaseResp.StatusCode != 0 {
		return nil, providerApplicationFailure(req.Provider, data.BaseResp.StatusCode, data.BaseResp.StatusMsg)
	}

	text := ""
	if len(data.Choices) > 0 {
		text = data.Choices[0].Message.Content
	}
	text, err = providerResponseText(req.Provider, text)
	if err != nil {
		return nil, err
	}
	cost := calcCost(req.Model, data.Usage.PromptTokens, data.Usage.CompletionTokens)

	return &Response{
		Content:      text,
		Model:        req.Model,
		InputTokens:  data.Usage.PromptTokens,
		OutputTokens: data.Usage.CompletionTokens,
		CostUSD:      cost,
	}, nil
}

func (p *Provider) minimaxCodingPlanVisionComplete(ctx context.Context, key, baseURL string, req Request) (*Response, error) {
	// The caller resolves defaults; vision must retain its configured destination.
	apiHost := strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/v1")
	mediaType := req.ImageType
	if mediaType == "" {
		mediaType = "image/jpeg"
	}
	payload := map[string]any{
		"prompt":    req.Prompt,
		"image_url": fmt.Sprintf("data:%s;base64,%s", mediaType, req.ImageBase64),
	}
	b, _ := json.Marshal(payload)

	httpReq, err := newProviderRequest(ctx, "minimax coding_plan_vlm", apiHost+"/v1/coding_plan/vlm", b)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+key)
	httpReq.Header.Set("MM-API-Source", "Minimax-MCP")

	resp, err := p.doProviderRequest("minimax coding_plan_vlm", httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, providerHTTPFailure("minimax coding_plan_vlm", resp.StatusCode)
	}

	var data struct {
		Content  string `json:"content"`
		BaseResp struct {
			StatusCode int    `json:"status_code"`
			StatusMsg  string `json:"status_msg"`
		} `json:"base_resp"`
	}
	if err := decodeProviderResponse("minimax coding_plan_vlm", resp.Body, &data); err != nil {
		return nil, err
	}
	if data.BaseResp.StatusCode != 0 {
		return nil, providerApplicationFailure("minimax", data.BaseResp.StatusCode, data.BaseResp.StatusMsg)
	}
	text, err := providerResponseText("minimax coding_plan_vlm", data.Content)
	if err != nil {
		return nil, err
	}

	return &Response{
		Content: strings.TrimSpace(text),
		Model:   req.Model,
	}, nil
}

const maxCredentialSettingsBytes = 1 << 20

func (p *Provider) ensureKeys() error {
	return p.ensureKeysContext(context.Background())
}

func (p *Provider) ensureKeysContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// #348: offline-first — zero outbound authority calls. Use local/env
	// credentials; loadKeysFromEnvLocked stamps fetchedAt so the snapshot goes
	// fresh and later calls short-circuit here without any HTTP.
	if p.cfg.WordPress.OfflineFirst {
		p.keysMu.Lock()
		if p.credentialCacheFreshLocked() {
			p.keysMu.Unlock()
			return nil
		}
		p.clearCredentialSnapshotLocked()
		p.loadKeysFromEnvLocked()
		p.keysMu.Unlock()
		return nil
	}
	p.keysMu.RLock()
	if p.credentialCacheFreshLocked() {
		p.keysMu.RUnlock()
		return nil
	}
	p.keysMu.RUnlock()
	p.keysMu.Lock()
	if err := ctx.Err(); err != nil {
		p.keysMu.Unlock()
		return err
	}
	// Another refresh may have published while this caller waited for the lock.
	if p.credentialCacheFreshLocked() {
		p.keysMu.Unlock()
		return nil
	}
	p.clearCredentialSnapshotLocked()
	epoch := p.keysEpoch
	p.keysMu.Unlock()

	url := p.cfg.RESTURL("ai-settings")
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return fmt.Errorf("invalid credential settings endpoint")
	}
	req.Header.Set("X-Webhook-Secret", p.cfg.WordPress.WebhookSecret)

	client := httpboundary.OriginBoundClient(p.client)
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		p.setAuthority("unreachable", 0)
		// URL/header/transport errors may contain credentials; never wrap them.
		return fmt.Errorf("credential settings transport failed")
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCredentialSettingsBytes+1))
	defer redactedString(body).wipe()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("credential settings response read failed")
	}
	if len(body) > maxCredentialSettingsBytes {
		return fmt.Errorf("credential settings response exceeds size limit")
	}

	var settings struct {
		DefaultProvider string                      `json:"default_provider"`
		DefaultModel    string                      `json:"default_model"`
		Anthropic       struct{ Key, Model string } `json:"anthropic"`
		OpenAI          struct{ Key, Model string } `json:"openai"`
		OpenRouter      struct{ Key, Model string } `json:"openrouter"`
		Fireworks       struct{ Key, Model string } `json:"fireworks"`
		Kimi            struct{ Key, Model string } `json:"kimi"`
		MiniMax         struct{ Key, Model string } `json:"minimax"`
		Qwen            struct{ Key, Model string } `json:"qwen"`
	}
	var decodeErr error
	if resp.StatusCode == http.StatusOK {
		decodeErr = json.Unmarshal(body, &settings)
	}
	// Publish keys, defaults and the model projection as one generation. Both
	// successful settings and legacy env fallback obey cancellation/invalidation.
	p.keysMu.Lock()
	defer p.keysMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if epoch != p.keysEpoch {
		return errCredentialCacheInvalidated
	}
	if resp.StatusCode != 200 {
		p.setAuthority("degraded", resp.StatusCode)
		log.Printf("[ai] WARNING: WP /ai-settings returned HTTP %d — falling back to env vars", resp.StatusCode)
		p.loadKeysFromEnvLocked()
		return nil
	}

	if decodeErr != nil {
		p.setAuthority("degraded", resp.StatusCode)
		log.Printf("[ai] WARNING: WP /ai-settings returned invalid JSON — falling back to env vars")
		p.loadKeysFromEnvLocked()
		return nil
	}

	// Update runtime config with WP-managed defaults, then allow explicit env overrides.
	if settings.DefaultProvider != "" {
		p.cfg.AI.DefaultProvider = settings.DefaultProvider
		log.Printf("[ai] default provider from WP: %s", settings.DefaultProvider)
	}
	if settings.DefaultModel != "" {
		p.cfg.AI.DefaultModel = settings.DefaultModel
		log.Printf("[ai] default model from WP: %s", settings.DefaultModel)
	}
	if v := envOr("UIAI_DEFAULT_PROVIDER", ""); v != "" {
		p.cfg.AI.DefaultProvider = v
		log.Printf("[ai] default provider from env override: %s", v)
	}
	if v := envOr("UIAI_DEFAULT_MODEL", ""); v != "" {
		p.cfg.AI.DefaultModel = v
		log.Printf("[ai] default model from env override: %s", v)
	}

	merge := func(primary, fallback string) string {
		if primary != "" {
			return primary
		}
		return fallback
	}

	p.keys.wipe()
	p.keys = aiKeys{
		Anthropic:  redactedString(merge(settings.Anthropic.Key, envOr("ANTHROPIC_API_KEY", ""))),
		OpenAI:     redactedString(merge(settings.OpenAI.Key, envOr("OPENAI_API_KEY", ""))),
		OpenRouter: redactedString(merge(settings.OpenRouter.Key, envOr("OPENROUTER_API_KEY", ""))),
		Fireworks:  redactedString(merge(settings.Fireworks.Key, envOr("FIREWORKS_API_KEY", ""))),
		Kimi:       redactedString(merge(settings.Kimi.Key, envOr("KIMI_API_KEY", ""))),
		MiniMax:    redactedString(merge(settings.MiniMax.Key, envOr("MINIMAX_API_KEY", ""))),
		Qwen:       redactedString(merge(settings.Qwen.Key, envOr("QWEN_API_KEY", ""))),
		fetchedAt:  p.credentialTime(),
	}

	// Build available models list from WP settings.
	// Only include providers that have an API key configured.
	var models []ProviderModel
	seen := map[string]bool{}

	// Default model first.
	dm := p.cfg.AI.DefaultModel
	dp := p.cfg.AI.DefaultProvider
	if dm != "" {
		models = append(models, ProviderModel{ID: dm, Name: dm, Provider: dp, Default: true})
		seen[dm] = true
	}

	// Each configured provider: add its model if key is set.
	type pm struct {
		provider, key, model string
	}
	configured := []pm{
		{"anthropic", settings.Anthropic.Key, settings.Anthropic.Model},
		{"openai", settings.OpenAI.Key, settings.OpenAI.Model},
		{"openrouter", settings.OpenRouter.Key, settings.OpenRouter.Model},
		{"fireworks", settings.Fireworks.Key, settings.Fireworks.Model},
		{"kimi", settings.Kimi.Key, settings.Kimi.Model},
		{"minimax", settings.MiniMax.Key, settings.MiniMax.Model},
		{"qwen", settings.Qwen.Key, settings.Qwen.Model},
	}
	for _, c := range configured {
		if c.key != "" && c.model != "" && !seen[c.model] {
			models = append(models, ProviderModel{ID: c.model, Name: c.model, Provider: c.provider})
			seen[c.model] = true
		}
	}

	p.modelsMu.Lock()
	p.models = models
	p.modelsMu.Unlock()
	log.Printf("[ai] loaded %d available models from WP settings", len(models))

	p.setAuthority("reachable", resp.StatusCode)
	return nil
}

// Caller holds keysMu and has checked the refresh generation/context.
func (p *Provider) loadKeysFromEnvLocked() {
	keys := aiKeys{
		Anthropic:  redactedString(envOr("ANTHROPIC_API_KEY", "")),
		OpenAI:     redactedString(envOr("OPENAI_API_KEY", "")),
		OpenRouter: redactedString(envOr("OPENROUTER_API_KEY", "")),
		Fireworks:  redactedString(envOr("FIREWORKS_API_KEY", "")),
		Kimi:       redactedString(envOr("KIMI_API_KEY", "")),
		MiniMax:    redactedString(envOr("MINIMAX_API_KEY", "")),
		Qwen:       redactedString(envOr("QWEN_API_KEY", "")),
		fetchedAt:  p.credentialTime(),
	}
	if v := envOr("UIAI_DEFAULT_PROVIDER", ""); v != "" {
		p.cfg.AI.DefaultProvider = v
	}
	if v := envOr("UIAI_DEFAULT_MODEL", ""); v != "" {
		p.cfg.AI.DefaultModel = v
	}

	p.keys.wipe()
	p.keys = keys

	models := []ProviderModel{}
	if p.cfg.AI.DefaultProvider != "" && p.cfg.AI.DefaultModel != "" {
		models = append(models, ProviderModel{ID: p.cfg.AI.DefaultModel, Name: p.cfg.AI.DefaultModel, Provider: p.cfg.AI.DefaultProvider, Default: true})
	}
	p.modelsMu.Lock()
	p.models = models
	p.modelsMu.Unlock()
	log.Printf("[ai] loaded %d available models from env fallback", len(models))
}

func calcCost(model string, inTok, outTok int) float64 {
	costs, ok := modelCosts[model]
	if !ok {
		costs = [2]float64{0.000003, 0.000015} // unknown model — estimate at $3/$15 per M tokens
	}
	return float64(inTok)*costs[0] + float64(outTok)*costs[1]
}

func envOr(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return fallback
}
