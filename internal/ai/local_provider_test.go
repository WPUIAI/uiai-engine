package ai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/config"
)

// openAIChatFixture is a minimal OpenAI-compatible chat completion response
// the unified provider client can decode.
const openAIChatFixture = `{"choices":[{"message":{"content":"local-ok"}}],"usage":{"prompt_tokens":2,"completion_tokens":3}}`

type authCapturingTransport struct {
	authHeader string
	called     int
}

func (f *authCapturingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.authHeader = r.Header.Get("Authorization")
	f.called++
	return &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(openAIChatFixture)),
		Request:    r,
	}, nil
}

type neverCalledTransport struct {
	t *testing.T
}

func (f neverCalledTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.t.Errorf("request must not be sent: %s %s", r.Method, r.URL)
	return nil, errors.New("transport must not be called")
}

// newKeylessTestProvider builds a Provider with no credentials configured and
// the key-fetch fence set so ensureKeysContext never contacts WP.
func newKeylessTestProvider(t *testing.T, apiURL string, localFlag bool) *Provider {
	t.Helper()
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "")
	cfg := &config.Config{}
	cfg.AI.Providers = map[string]config.AIProviderConfig{
		"openai": {APIURL: apiURL, Local: localFlag},
	}
	p := NewProvider(cfg)
	p.keys.fetchedAt = time.Now()
	p.keysTTL = 300 * time.Second
	return p
}

// TestCompleteLoopbackEndpointAcceptsEmptyKeyWithoutAuthHeader covers the
// self-hosted path: a keyless OpenAI-compatible server on loopback (llama.cpp,
// vLLM, Ollama) must work with no credential configured, and the engine must
// not send an empty "Bearer " Authorization header that some servers reject.
func TestCompleteLoopbackEndpointAcceptsEmptyKeyWithoutAuthHeader(t *testing.T) {
	var seen string
	var called int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called++
		seen = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(openAIChatFixture))
	}))
	defer srv.Close()

	p := newKeylessTestProvider(t, srv.URL, false)
	p.client = srv.Client()

	out, err := p.Complete(context.Background(), Request{
		Provider: "openai", Model: "fixture-model", Prompt: "hello",
	})
	if err != nil {
		t.Fatalf("loopback keyless completion failed: %v", err)
	}
	if out == nil || out.Content != "local-ok" {
		t.Fatalf("unexpected completion: %#v", out)
	}
	if called != 1 {
		t.Fatalf("expected exactly 1 request, got %d", called)
	}
	if seen != "" {
		t.Fatalf("expected no Authorization header for keyless loopback endpoint, got %q", seen)
	}
}

// TestCompleteRemoteEndpointStillRequiresKey guards the fail-closed side:
// a typo'd or remote URL must never silently drop authentication.
func TestCompleteRemoteEndpointStillRequiresKey(t *testing.T) {
	p := newKeylessTestProvider(t, "https://api.remote.invalid/v1", false)
	p.client = &http.Client{Transport: neverCalledTransport{t: t}}

	_, err := p.Complete(context.Background(), Request{
		Provider: "openai", Model: "fixture-model", Prompt: "hello",
	})
	if err == nil {
		t.Fatal("expected error for keyless remote provider")
	}
	if !strings.Contains(err.Error(), "API key not configured") {
		t.Fatalf("expected key-not-configured error, got: %v", err)
	}
}

// TestCompleteLocalFlagAllowsKeylessRemoteEndpoint covers the explicit
// operator declaration: `local: true` on a remote host skips the key
// requirement (e.g. a Tailscale-exposed inference box with its own auth).
func TestCompleteLocalFlagAllowsKeylessRemoteEndpoint(t *testing.T) {
	tr := &authCapturingTransport{}
	p := newKeylessTestProvider(t, "https://local.remote.invalid/v1", true)
	p.client = &http.Client{Transport: tr}

	out, err := p.Complete(context.Background(), Request{
		Provider: "openai", Model: "fixture-model", Prompt: "hello",
	})
	if err != nil || out == nil || out.Content != "local-ok" {
		t.Fatalf("local-flag keyless completion failed: err=%v out=%#v", err, out)
	}
	if tr.authHeader != "" {
		t.Fatalf("expected no Authorization header for local:true endpoint, got %q", tr.authHeader)
	}
}

// TestCompleteRemoteEndpointWithKeyStillSendsAuthHeader is the regression
// guard for the normal hosted path.
func TestCompleteRemoteEndpointWithKeyStillSendsAuthHeader(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-real")
	cfg := &config.Config{}
	cfg.AI.Providers = map[string]config.AIProviderConfig{
		"openai": {APIURL: "https://api.remote.invalid/v1"},
	}
	p := NewProvider(cfg)
	p.keys.OpenAI = redactedString("sk-real")
	p.keys.fetchedAt = time.Now()
	p.keysTTL = 300 * time.Second
	tr := &authCapturingTransport{}
	p.client = &http.Client{Transport: tr}

	_, err := p.Complete(context.Background(), Request{
		Provider: "openai", Model: "fixture-model", Prompt: "hello",
	})
	if err != nil {
		t.Fatalf("keyed completion failed: %v", err)
	}
	if tr.authHeader != "Bearer sk-real" {
		t.Fatalf("expected Bearer auth header, got %q", tr.authHeader)
	}
}
