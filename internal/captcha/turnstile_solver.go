package captcha

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/vision"
)

// ─── Cloudflare Turnstile solver ──────────────────────────────────────────
//
// Turnstile is Cloudflare's CAPTCHA-free challenge. It typically renders
// as a widget that auto-resolves after a brief verification, or requires
// a single checkbox click. The token appears in a hidden input named
// cf-turnstile-response.
//
// Flow:
//   1. Find the .cf-turnstile widget or turnstile iframe
//   2. Click the widget (checkbox) if present
//   3. Wait for the cf-turnstile-response token (bounded wait, up to 30s)
//   4. Return solved when the token appears
//
// This is the simplest solver — no VLM image classification needed.

const tsWidgetJS = `
	(() => {
		// Find the .cf-turnstile widget
		const widget = document.querySelector('.cf-turnstile');
		if (widget) {
			const rect = widget.getBoundingClientRect();
			return JSON.stringify({found: "widget", x: rect.x, y: rect.y, w: rect.width, h: rect.height});
		}
		// Find the turnstile iframe
		const frames = document.querySelectorAll('iframe');
		for (const f of frames) {
			if ((f.src || '').includes('challenges.cloudflare.com') || (f.title || '').includes('Turnstile')) {
				const rect = f.getBoundingClientRect();
				if (rect.width > 0) {
					return JSON.stringify({found: "iframe", x: rect.x, y: rect.y, w: rect.width, h: rect.height});
				}
			}
		}
		// Already solved? (token present)
		const token = document.querySelector('[name="cf-turnstile-response"]');
		if (token && token.value && token.value.length > 10) return JSON.stringify({found: "solved"});
		return JSON.stringify({found: "none"});
	})()
`

const tsTokenCheckJS = `
	(() => {
		const token = document.querySelector('[name="cf-turnstile-response"]');
		if (token && token.value && token.value.length > 10) return "SOLVED";
		// Also check for the widget becoming invisible (solved state)
		const widget = document.querySelector('.cf-turnstile');
		if (widget) {
			const style = window.getComputedStyle(widget);
			const rect = widget.getBoundingClientRect();
			if (style.display === 'none' || rect.width === 0) return "SOLVED";
		}
		return "NOT_SOLVED";
	})()
`

// SolveTurnstile solves a Cloudflare Turnstile challenge in a live session.
func (s *Solver) SolveTurnstile(ctx context.Context, sess *vision.Session, cfg SolveConfig) *SolveResponse {
	start := time.Now()

	// Step 1: Find the widget
	widgetResult, _, err := sess.Eval(tsWidgetJS)
	if err != nil {
		return &SolveResponse{Solved: false, Type: "turnstile", Error: "widget detect failed: " + err.Error(), Method: "token_wait"}
	}
	if widgetResult == "" || widgetResult == "<nil>" {
		return &SolveResponse{Solved: false, Type: "turnstile", Error: "no turnstile widget on page", Method: "token_wait"}
	}

	// Parse widget position
	type tsWidget struct {
		Found string  `json:"found"`
		X     float64 `json:"x"`
		Y     float64 `json:"y"`
		W     float64 `json:"w"`
		H     float64 `json:"h"`
	}
	var widget tsWidget
	if err := json.Unmarshal([]byte(widgetResult), &widget); err != nil {
		return &SolveResponse{Solved: false, Type: "turnstile", Error: "widget JSON parse failed", Method: "token_wait"}
	}

	// Check if already solved
	if widget.Found == "solved" {
		log.Printf("[turnstile] already solved (token present)")
		return &SolveResponse{Solved: true, Type: "turnstile", Method: "passive", Attempts: 1}
	}
	if widget.Found == "none" {
		return &SolveResponse{Solved: false, Type: "turnstile", Error: "no turnstile widget found", Method: "token_wait"}
	}

	// #374: Cloudflare managed challenges self-clear without interaction.
	// Clicking the widget (and re-clicking every 5s) fights the auto-clear
	// and has been observed to crash the tab on interstitial pages. Wait
	// passively for the token first; only interact when passivity fails.
	passiveWait := 15
	for i := 0; i < passiveWait; i++ {
		time.Sleep(1 * time.Second)
		checkResult, _, _ := sess.Eval(tsTokenCheckJS)
		if checkResult == "SOLVED" {
			log.Printf("[turnstile] SOLVED passively in %d seconds (no clicks)", i+1)
			return &SolveResponse{
				Solved:     true,
				Type:       "turnstile",
				Method:     "passive_wait",
				Attempts:   1,
				DurationMs: time.Since(start).Milliseconds(),
			}
		}
	}

	// Step 2: Click the widget (center of the widget area — the checkbox)
	log.Printf("[turnstile] clicking widget at (%.0f, %.0f)", widget.X+widget.W/2, widget.Y+widget.H/2)
	sess.ClickAt(int(widget.X+widget.W/2), int(widget.Y+widget.H/2))

	// Step 3: Wait for the token (bounded wait, up to 30 seconds)
	maxWait := 30
	if cfg.MaxAttempts > 0 {
		maxWait = cfg.MaxAttempts
	}

	for i := 0; i < maxWait; i++ {
		time.Sleep(1 * time.Second)

		checkResult, _, _ := sess.Eval(tsTokenCheckJS)
		if checkResult == "SOLVED" {
			log.Printf("[turnstile] SOLVED in %d seconds", i+1)
			return &SolveResponse{
				Solved:     true,
				Type:       "turnstile",
				Method:     "token_wait",
				Attempts:   1,
				DurationMs: time.Since(start).Milliseconds(),
			}
		}

		// Click again every 5 seconds (some widgets need re-clicking)
		if i > 0 && i%5 == 0 {
			sess.ClickAt(int(widget.X+widget.W/2), int(widget.Y+widget.H/2))
			log.Printf("[turnstile] re-clicking widget at second %d", i+1)
		}
	}

	return &SolveResponse{
		Solved:     false,
		Type:       "turnstile",
		Attempts:   maxWait,
		Method:     "token_wait",
		DurationMs: time.Since(start).Milliseconds(),
		Error:      fmt.Sprintf("token did not appear after %d seconds", maxWait),
	}
}
