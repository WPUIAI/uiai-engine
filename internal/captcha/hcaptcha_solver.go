package captcha

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/ai"
	"github.com/WPUIAI/uiai-engine/internal/vision"
)

// ─── hCaptcha solver ───────────────────────────────────────────────────────
//
// hCaptcha renders in a cross-origin iframe from newassets.hcaptcha.com.
// We cannot access its DOM, but we CAN:
//   - Screenshot the full rendered page (captures iframe content visually)
//   - Click at viewport coordinates (ClickAt / ClickXYRaw)
//   - Send screenshots to the engine VLM provider for classification
//
// Flow:
//   1. Detect the hCaptcha widget (checkbox iframe)
//   2. Click the checkbox to trigger the challenge
//   3. Wait for the challenge to render (grid of images + prompt)
//   4. Screenshot the page
//   5. VLM: identify the prompt, grid layout, and matching tiles
//   6. Click matching tiles by coordinate
//   7. Click the Verify button
//   8. Check for token or new challenge round

const hcWidgetDetectJS = `
	(() => {
		const cb = document.querySelector('iframe[title*="checkbox for hCaptcha"]');
		if (cb) {
			const r = cb.getBoundingClientRect();
			return JSON.stringify({found: "checkbox", x: r.x, y: r.y, w: r.width, h: r.height});
		}
		const frames = document.querySelectorAll('iframe');
		for (const f of frames) {
			if ((f.title || '').includes('challenge') || ((f.src || '').includes('hcaptcha.com') && f.getBoundingClientRect().width > 200)) {
				const r = f.getBoundingClientRect();
				if (r.width > 200 && r.height > 150) {
					return JSON.stringify({found: "challenge", x: r.x, y: r.y, w: r.width, h: r.height});
				}
			}
		}
		const resp = document.querySelector('[name="h-captcha-response"], [name="g-recaptcha-response"]');
		if (resp && resp.value && resp.value.length > 10) return JSON.stringify({found: "solved"});
		return JSON.stringify({found: "none"});
	})()
`

const hcTokenCheckJS = `
	(() => {
		const resp = document.querySelector('[name="h-captcha-response"], [name="g-recaptcha-response"]');
		if (resp && resp.value && resp.value.length > 10) return "SOLVED";
		const frames = document.querySelectorAll('iframe');
		for (const f of frames) {
			if ((f.src || '').includes('hcaptcha.com') && (f.title || '').includes('challenge')) {
				const r = f.getBoundingClientRect();
				if (r.width > 200 && r.height > 150) return "CHALLENGE";
			}
		}
		return "NO_TOKEN";
	})()
`

// hcaptchaWidget describes a detected widget position.
type hcaptchaWidget struct {
	Found string  `json:"found"`
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	W     float64 `json:"w"`
	H     float64 `json:"h"`
}

// hcaptchaAnalysis is the VLM's classification of the challenge.
type hcaptchaAnalysis struct {
	Prompt string `json:"prompt"`
	Rows   int    `json:"rows"`
	Cols   int    `json:"cols"`
	Tiles  []struct {
		Row int `json:"row"`
		Col int `json:"col"`
	} `json:"tiles"`
	ChallengeBox struct {
		X float64 `json:"x"`
		Y float64 `json:"y"`
		W float64 `json:"w"`
		H float64 `json:"h"`
	} `json:"challenge_box"`
	Error string `json:"error"`
}

// SolveHcaptcha solves an hCaptcha challenge in a live browser session.
func (s *Solver) SolveHcaptcha(ctx context.Context, sess *vision.Session, cfg SolveConfig) *SolveResponse {
	start := time.Now()
	solveCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	maxAttempts := 3
	if cfg.MaxAttempts > 0 {
		maxAttempts = cfg.MaxAttempts
	}
	maxRounds := 4

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		log.Printf("[hcaptcha] attempt %d/%d", attempt, maxAttempts)
		result := s.attemptHcaptcha(solveCtx, sess, maxRounds)
		if result.Solved {
			result.DurationMs = time.Since(start).Milliseconds()
			result.Attempts = attempt
			return result
		}
		if attempt < maxAttempts {
			log.Printf("[hcaptcha] attempt %d failed: %s — retrying", attempt, result.Error)
			time.Sleep(2 * time.Second)
		}
	}

	return &SolveResponse{
		Solved:     false,
		Type:       "hcaptcha",
		Attempts:   maxAttempts,
		Method:     "vlm_screenshot",
		DurationMs: time.Since(start).Milliseconds(),
		Error:      "exhausted all attempts",
	}
}

// attemptHcaptcha runs one attempt at solving hCaptcha.
func (s *Solver) attemptHcaptcha(ctx context.Context, sess *vision.Session, maxRounds int) *SolveResponse {

	// Step 1: Detect widget state
	widget, err := detectHcaptchaWidget(sess)
	if err != nil {
		return &SolveResponse{Solved: false, Type: "hcaptcha", Error: err.Error(), Method: "vlm_screenshot"}
	}

	switch widget.Found {
	case "solved":
		return &SolveResponse{Solved: true, Type: "hcaptcha", Method: "passive", Rounds: 0}
	case "none":
		return &SolveResponse{Solved: false, Type: "hcaptcha", Error: "no hCaptcha widget on page", Method: "vlm_screenshot"}
	case "checkbox":
		log.Printf("[hcaptcha] clicking checkbox at (%.0f, %.0f)", widget.X+15, widget.Y+widget.H/2)
		sess.ClickAt(int(widget.X+15), int(widget.Y+widget.H/2))
		time.Sleep(3 * time.Second)

		widget2, err := detectHcaptchaWidget(sess)
		if err != nil {
			return &SolveResponse{Solved: false, Type: "hcaptcha", Error: "post-click detect failed: " + err.Error(), Method: "vlm_screenshot"}
		}
		if widget2.Found == "solved" {
			return &SolveResponse{Solved: true, Type: "hcaptcha", Method: "passive_checkbox", Rounds: 0}
		}
		if widget2.Found != "challenge" {
			return &SolveResponse{Solved: false, Type: "hcaptcha", Error: "challenge did not appear after checkbox click (found=" + widget2.Found + ")", Method: "vlm_screenshot"}
		}
		widget = widget2
	case "challenge":
		// Challenge already visible
	}

	// Step 2: Solve challenge rounds
	for round := 1; round <= maxRounds; round++ {
		log.Printf("[hcaptcha] round %d/%d", round, maxRounds)

		// Get challenge iframe position
		posJS := `
			(() => {
				const frames = document.querySelectorAll('iframe');
				for (const f of frames) {
					const src = f.src || '';
					const title = f.title || '';
					if (src.includes('hcaptcha.com') && (title.includes('challenge') || title.includes('hCaptcha'))) {
						const r = f.getBoundingClientRect();
						if (r.width > 200 && r.height > 150) {
							return JSON.stringify({x: r.x, y: r.y, w: r.width, h: r.height});
						}
					}
				}
				for (const f of frames) {
					if ((f.src || '').includes('hcaptcha.com')) {
						const r = f.getBoundingClientRect();
						if (r.width > 200 && r.height > 150) {
							return JSON.stringify({x: r.x, y: r.y, w: r.width, h: r.height});
						}
					}
				}
				return "";
			})()
		`
		pos, _, _ := sess.Eval(posJS)
		if pos == "" || pos == "<nil>" {
			return &SolveResponse{Solved: false, Type: "hcaptcha", Error: fmt.Sprintf("challenge iframe not found in round %d", round), Method: "vlm_screenshot"}
		}

		var framePos hcaptchaWidget
		if err := json.Unmarshal([]byte(pos), &framePos); err != nil {
			return &SolveResponse{Solved: false, Type: "hcaptcha", Error: "bad frame position JSON", Method: "vlm_screenshot"}
		}

		// Scroll into view if needed
		if framePos.Y > 600 || framePos.Y < 0 {
			sess.Eval(fmt.Sprintf("window.scrollBy(0, %d)", int(framePos.Y-100)))
			time.Sleep(500 * time.Millisecond)
			pos2, _, _ := sess.Eval(`
				(() => {
					const frames = document.querySelectorAll('iframe');
					for (const f of frames) {
						if ((f.src || '').includes('hcaptcha.com')) {
							const r = f.getBoundingClientRect();
							if (r.width > 200) return JSON.stringify({x: r.x, y: r.y, w: r.width, h: r.height});
						}
					}
					return "";
				})()
			`)
			if pos2 != "" && pos2 != "<nil>" {
				json.Unmarshal([]byte(pos2), &framePos)
			}
		}

		// Step 3: Screenshot the page
		snap, err := sess.Screenshot("jpeg", 90)
		if err != nil {
			log.Printf("[hcaptcha] screenshot failed: %v", err)
			continue
		}
		imgB64 := snap.Screenshot // SnapResult.Screenshot is already base64

		// Step 4: VLM analysis
		vlmPrompt := fmt.Sprintf(
			"This is a screenshot of a webpage with an hCaptcha challenge.\n"+
				"The challenge iframe is approximately at position x=%.0f, y=%.0f with size %.0fx%.0f pixels.\n\n"+
				"Analyze the hCaptcha challenge visible in this screenshot:\n"+
				"1. What is the task prompt text? (e.g., \"Please select all images containing a cat\")\n"+
				"2. How many rows and columns of image tiles are there?\n"+
				"3. Which tiles match the prompt? Give row/column positions (0-indexed, row 0 is top).\n\n"+
				"IMPORTANT: The challenge iframe is the box containing the image grid. Tiles are the individual images within the grid.\n\n"+
				"Return ONLY valid JSON:\n"+
				"{\"prompt\": \"...\", \"rows\": N, \"cols\": N, \"tiles\": [{\"row\": 0, \"col\": 0}], \"challenge_box\": {\"x\": N, \"y\": N, \"w\": N, \"h\": N}}\n\n"+
				"If you cannot see an hCaptcha challenge in the screenshot, return:\n"+
				"{\"error\": \"not_visible\"}",
			framePos.X, framePos.Y, framePos.W, framePos.H)

		req := ai.Request{
			Prompt:      vlmPrompt,
			ImageBase64: imgB64,
			ImageType:   "image/jpeg",
		}
		if s.Config.DefaultModel != "" {
			req.Model = s.Config.DefaultModel
		}
		if s.Config.DefaultProvider != "" {
			req.Provider = s.Config.DefaultProvider
		}

		resp, err := s.AI.Complete(ctx, req)
		if err != nil {
			log.Printf("[hcaptcha] VLM call failed: %v", err)
			continue
		}

		// Step 5: Parse VLM response
		var analysis hcaptchaAnalysis
		if err := parseHcaptchaVLM(resp.Content, &analysis); err != nil {
			log.Printf("[hcaptcha] VLM parse error: %v (response: %.100s)", err, resp.Content)
			continue
		}

		if analysis.Error != "" {
			log.Printf("[hcaptcha] VLM reports: %s", analysis.Error)
			continue
		}

		if analysis.Rows == 0 || analysis.Cols == 0 {
			log.Printf("[hcaptcha] VLM returned no grid dims")
			continue
		}

		log.Printf("[hcaptcha] VLM: prompt=%q grid=%dx%d tiles=%d", analysis.Prompt, analysis.Rows, analysis.Cols, len(analysis.Tiles))

		// Use VLM's challenge box if provided, else the iframe position
		boxX, boxY, boxW, boxH := framePos.X, framePos.Y, framePos.W, framePos.H
		if analysis.ChallengeBox.W > 0 && analysis.ChallengeBox.H > 0 {
			boxX, boxY, boxW, boxH = analysis.ChallengeBox.X, analysis.ChallengeBox.Y, analysis.ChallengeBox.W, analysis.ChallengeBox.H
		}

		// Step 6: Click matching tiles
		gridAreaH := boxH - 35 - 40 // header + footer estimate
		if gridAreaH < 50 {
			gridAreaH = boxH - 70
		}

		for _, tile := range analysis.Tiles {
			tileX := boxX + (float64(tile.Col)+0.5)*(boxW/float64(analysis.Cols))
			tileY := boxY + 35 + (float64(tile.Row)+0.5)*(gridAreaH/float64(analysis.Rows))
			log.Printf("[hcaptcha] clicking tile (%d,%d) at (%.0f, %.0f)", tile.Row, tile.Col, tileX, tileY)
			sess.ClickAt(int(tileX), int(tileY))
			time.Sleep(150 * time.Millisecond)
		}

		// Step 7: Click Verify
		verifyX := boxX + boxW/2
		verifyY := boxY + boxH - 25
		log.Printf("[hcaptcha] clicking verify at (%.0f, %.0f)", verifyX, verifyY)
		sess.ClickAt(int(verifyX), int(verifyY))
		time.Sleep(3 * time.Second)

		// Step 8: Check result
		checkResult, _, _ := sess.Eval(hcTokenCheckJS)
		if checkResult == "SOLVED" {
			log.Printf("[hcaptcha] SOLVED in round %d", round)
			return &SolveResponse{Solved: true, Type: "hcaptcha", Method: "vlm_screenshot", Rounds: round}
		}
		if checkResult == "NO_TOKEN" {
			log.Printf("[hcaptcha] round %d: no token yet, challenge may have refreshed", round)
		}
	}

	return &SolveResponse{Solved: false, Type: "hcaptcha", Method: "vlm_screenshot", Error: "all rounds exhausted"}
}

// detectHcaptchaWidget checks the page for hCaptcha widgets.
func detectHcaptchaWidget(sess *vision.Session) (*hcaptchaWidget, error) {
	result, _, err := sess.Eval(hcWidgetDetectJS)
	if err != nil {
		return nil, fmt.Errorf("widget detect eval: %w", err)
	}
	if result == "" || result == "<nil>" {
		return nil, fmt.Errorf("empty widget detect result")
	}
	var w hcaptchaWidget
	if err := json.Unmarshal([]byte(result), &w); err != nil {
		return nil, fmt.Errorf("widget JSON parse: %w", err)
	}
	return &w, nil
}

// parseHcaptchaVLM extracts JSON from a VLM response string.
func parseHcaptchaVLM(resp string, out *hcaptchaAnalysis) error {
	resp = strings.TrimSpace(resp)
	start := strings.Index(resp, "{")
	end := strings.LastIndex(resp, "}")
	if start == -1 || end == -1 || end <= start {
		return fmt.Errorf("no JSON object in VLM response")
	}
	jsonStr := resp[start : end+1]
	if err := json.Unmarshal([]byte(jsonStr), out); err != nil {
		return fmt.Errorf("JSON unmarshal: %w", err)
	}
	return nil
}
