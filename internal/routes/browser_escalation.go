package routes

import (
	"context"

	"github.com/WPUIAI/uiai-engine/internal/config"
	"github.com/WPUIAI/uiai-engine/internal/vision"
)

// SearchBrowserEscalator is the glue between the search-provider layer and the
// managed browser pool (#357 piece 1). The HTTP provider path and the browser
// path are otherwise disjoint: a provider_challenge is a hard error today even
// though a managed headless browser passes the same endpoint from the same
// egress IP. This interface lets runSearch turn that challenge into a
// transparent browser round-trip instead of a failure the agent must work
// around.
type SearchBrowserEscalator interface {
	// EscalateSearch navigates a managed browser page to the provider's search
	// endpoint for `query` and parses results from the rendered DOM. The bool
	// reports whether the browser path actually produced results; when it is
	// false the caller must keep its original challenge error. Implementations
	// must be safe for concurrent use and must not leak pool pages.
	EscalateSearch(ctx context.Context, provider, query string, limit int) ([]searchResult, bool, error)
}

// browserEscalator implements SearchBrowserEscalator over a vision pool.
type browserEscalator struct {
	pool vision.PoolSource
	cfg  *config.Config
}

// NewBrowserEscalator builds the search→browser escalation glue. A nil pool
// yields a nil escalator, which callers treat as "escalation unavailable"
// (vision disabled or not yet wired), preserving today's challenge behavior.
func NewBrowserEscalator(pool vision.PoolSource, cfg *config.Config) SearchBrowserEscalator {
	if pool == nil {
		return nil
	}
	return &browserEscalator{pool: pool, cfg: cfg}
}

// EscalateSearch implements SearchBrowserEscalator.
//
// Scope: only HTML-scraped providers benefit — the credentialed JSON APIs
// (brave, exa, tavily, searxng, wikipedia) are not challenge-prone and their
// bodies are not DOM. DDG is the canonical case, and its rendered markup is
// already understood by parseDDGResults, which we reuse verbatim on the
// browser-rendered DOM rather than writing a second parser.
func (e *browserEscalator) EscalateSearch(ctx context.Context, provider, query string, limit int) ([]searchResult, bool, error) {
	if provider != "ddg" {
		return nil, false, nil
	}
	endpoint, err := searchProviderEndpoint(e.cfg, provider)
	if err != nil {
		// No installed endpoint policy => nothing to navigate to.
		return nil, false, nil
	}
	q := endpoint.Query()
	q.Set("q", query)
	endpoint.RawQuery = q.Encode()

	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	page, err := e.pool.GetPage()
	if err != nil {
		return nil, false, err
	}
	defer e.pool.ReleasePage(page)

	if err := page.Navigate(endpoint.String()); err != nil {
		return nil, false, err
	}
	// Best-effort settle so a late anomaly redirect (if any) is reflected.
	_ = page.WaitLoad()
	html, err := page.HTML()
	if err != nil {
		return nil, false, err
	}
	results, challenged, err := parseDDGResults([]byte(html), limit)
	if err != nil {
		return nil, false, err
	}
	if challenged || len(results) == 0 {
		// The browser did not beat the challenge; keep the HTTP error.
		return nil, false, nil
	}
	return results, true, nil
}
