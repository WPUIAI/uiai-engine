## Captcha Solver — Agent Walkthrough

The UIAI engine has four captcha solvers built in. They are **fully agent-discoverable** and can be invoked two ways:

### How to use

**Method 1: Auto-invocation (preferred)**
When a browser session opens a page with a captcha, the engine auto-detects the type via DOM selectors and invokes the solver once. If the challenge is solved, the session resumes normally. You (the agent) do nothing.

**Method 2: Explicit invocation**
```json
{"tool": "browser_captcha_solve", "args": {"session_id": "<SESSION_ID>"}}
```
The engine auto-detects the type. Or override:
```json
{"tool": "browser_captcha_solve", "args": {"session_id": "<SESSION_ID>", "type": "hcaptcha"}}
```

### Detection selectors (auto)

| Type | DOM Selector |
|------|-------------|
| text | fallback when no other captcha detected |
| recaptcha_v2 | `iframe[title='reCAPTCHA']`, `[data-sitekey]` |
| hcaptcha | `iframe[title*='checkbox for hCaptcha']`, `[data-hcaptcha-widget-id]`, `iframe[src*='hcaptcha.com']` |
| turnstile | `.cf-turnstile`, `iframe[src*='challenges.cloudflare.com']` |

### Solver architecture (all follow the same pattern)

Each solver:
1. Detects the widget position in the viewport
2. Interacts (click checkbox, screenshot challenge, classify tiles via VLM, or wait for token)
3. Verifies the solve (token in hidden input, widget state change)
4. Returns `{solved: true/false, type, attempts, method, duration_ms, error}`

### Turnstile (simplest — click and wait)
- Clicks the widget center
- Waits up to 30 seconds for the `cf-turnstile-response` token
- Re-clicks every 5 seconds if the token doesn't appear
- No VLM image classification needed

### hCaptcha (screenshot VLM)
- Screenshots the full rendered page (captures the cross-origin iframe content visually)
- Sends the screenshot to the engine's AI provider with a classification prompt
- Parses the VLM's JSON response: task prompt, grid dimensions, matching tiles
- Clicks matching tiles at viewport coordinates (works across cross-origin iframes)
- Clicks the Verify button
- Repeats for new challenge rounds (up to 4 rounds, 3 attempts)

### reCAPTCHA v2 (grid VLM)
- Extracts the challenge image from the reCAPTCHA iframe (same-origin, DOM accessible)
- Sends to VLM for tile classification
- Clicks matching tiles via DOM selectors inside the iframe
- Audio fallback available

### Text (OCR/VLM)
- Screenshots or extracts the captcha image element
- Uses OCR (Tesseract/ddddocr) or VLM classification
- Multi-model voting for higher accuracy

### Verification (always)
After any solve attempt, verify:
```json
{"tool": "browser_snapshot", "args": {"session_id": "<SESSION_ID>"}}
```
Check that:
- The captcha widget is no longer visible or shows a success state
- The form is now submittable
- The session is in ACTIVE state (not AWAITING_AUTH)

### Error handling
If a solve fails:
- Check `session diagnostics` for the specific error
- Retry with explicit type override
- If the session is in AWAITING_AUTH, call `browser_captcha_solve` again
- If the solver exhausts attempts, the session may need to be cancelled (`browser_auth_cancel`) and reopened

### MCP bridge tool schema
```json
{
  "name": "browser_captcha_solve",
  "description": "Attempt the session's CAPTCHA challenge: text CAPTCHAs (OCR/VLM), reCAPTCHA v2 (grid + audio fallback), hCaptcha (screenshot VLM + coordinate click), and Cloudflare Turnstile (widget click + token wait). Sessions auto-invoke this once on captcha detection; call it explicitly for retries.",
  "inputSchema": {
    "type": "object",
    "properties": {
      "session_id": {"type": "string", "description": "Session ID from browser_open"},
      "type": {"type": "string", "enum": ["text", "recaptcha_v2", "turnstile", "hcaptcha"], "description": "Override the detected captcha type (hcaptcha auto-detected via iframe/src)"},
      "profile": {"type": "string", "description": "Optional site profile name from the captcha config"}
    },
    "required": ["session_id"]
  }
}
```
