package routes

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/config"
)

// executeSearchProvider is the sole per-provider cache/admission/normalization
// path for both fallback and explicitly requested research fanout.
func executeSearchProvider(req *http.Request, cfg *config.Config, provider, query string, limit int, ttl time.Duration) (results []searchResult, cached bool, err error) {
	if err := req.Context().Err(); err != nil {
		return nil, false, err
	}
	adapter := searchProviderMeta(provider).search
	if adapter == nil {
		return nil, false, fmt.Errorf("unsupported search provider")
	}
	if cfg != nil && cfg.Search.Providers[provider].Disabled {
		return nil, false, fmt.Errorf("search provider %s is disabled by configuration", provider)
	}
	runtime := searchBreakersFor(req)
	if ttl > 0 {
		if cached, ok := getCachedSearch(provider, query, limit, time.Now()); ok {
			return cached, true, nil
		}
		// #356: a recently challenged query is answered from the negative cache
		// before it can burn another provider round-trip or DDG pacing slot.
		if chErr, ok := getCachedChallenge(provider, query, limit, searchClock(runtime)); ok {
			return nil, false, chErr
		}
	}
	if provider == "ddg" {
		if err := runtime.admitDDGRequest(); err != nil {
			return nil, false, err
		}
	}
	attempt, wait := runtime.acquire(provider)
	if wait > 0 {
		return nil, false, &searchCircuitOpenError{retryAfter: wait}
	}
	// Fanout must not turn one adapter panic into a process-wide crash or leak a
	// half-open slot. No provider-controlled panic value enters diagnostics.
	defer func() {
		if recover() != nil {
			results = nil
			cached = false
			err = fmt.Errorf("search provider execution failed")
		}
		runtime.complete(provider, attempt, err)
	}()
	results, err = adapter(runtime.bindQuotaObservation(req.Context(), provider), cfg, query, limit)
	if req.Context().Err() != nil {
		err = req.Context().Err()
	}
	if err != nil {
		var use *upstreamSearchError
		if errors.As(err, &use) && use.setupReason == "provider_challenge" {
			// #357 piece 4: count the real challenge. The negative-cache replay above
			// returns early and is deliberately not counted.
			runtime.recordChallenge(provider)
			// #356: remember provider challenges so re-running the same query is cheap.
			if ttl > 0 {
				setCachedChallenge(provider, query, limit, use, searchClock(runtime).Add(searchChallengeBackoff))
			}
		}
		return nil, false, err
	}
	results = deduplicateSearchResults(results)
	annotateSearchEvidence(results, provider, query)
	if ttl > 0 {
		setCachedSearch(provider, query, limit, results, time.Now().Add(ttl))
	}
	return results, false, nil
}

// searchClock resolves the clock for cache/expiry decisions. Managed requests
// carry the breaker runtime's (possibly test-controlled) clock; unmanaged
// requests fall back to wall time.
func searchClock(b *SearchRuntime) time.Time {
	if b != nil && b.now != nil {
		return b.now()
	}
	return time.Now()
}
