package vision

import (
	"fmt"
	"strconv"

	"github.com/go-rod/rod"
)

// defaultChromeMajor is the legacy hardcoded Chrome major used when the real
// browser version cannot be detected (#349). It matches the historical
// defaultPoolUserAgents value so behavior is unchanged when detection fails.
const defaultChromeMajor = 155

// ParseChromeMajor extracts the Chrome major version from a product string
// such as "Google Chrome 156.0.7734.75", "HeadlessChrome/156.0.7734.75", or a
// bare "156.0.7734.75". It returns the integer before the first dot of the
// first numeric run, or 0 when no version is present (#349).
func ParseChromeMajor(product string) int {
	i := 0
	for i < len(product) && (product[i] < '0' || product[i] > '9') {
		i++
	}
	if i >= len(product) {
		return 0
	}
	j := i
	for j < len(product) && product[j] >= '0' && product[j] <= '9' {
		j++
	}
	major, err := strconv.Atoi(product[i:j])
	if err != nil {
		return 0
	}
	return major
}

// DerivePoolUserAgents builds the default desktop UA pool for the given Chrome
// major version, so the advertised version tracks the browser actually launched
// instead of a hardcoded constant (#349). version <= 0 falls back to the legacy
// default. The three entries mirror the historical defaultPoolUserAgents
// (macOS, Windows, Linux) with only the version differing.
func DerivePoolUserAgents(version int) []string {
	if version <= 0 {
		version = defaultChromeMajor
	}
	tmpl := "Mozilla/5.0 (%s) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%d.0.0.0 Safari/537.36"
	return []string{
		fmt.Sprintf(tmpl, "Macintosh; Intel Mac OS X 10_15_7", version),
		fmt.Sprintf(tmpl, "Windows NT 10.0; Win64; x64", version),
		fmt.Sprintf(tmpl, "X11; Linux x86_64", version),
	}
}

// chromeMajorFromBrowser asks the browser for its version over CDP
// (Browser.getVersion) and returns the Chrome major (#349). It is the live
// source of truth: after a Chrome major upgrade the derived UA follows with no
// code change.
func chromeMajorFromBrowser(browser *rod.Browser) (int, error) {
	if browser == nil {
		return 0, fmt.Errorf("no browser")
	}
	v, err := browser.Version()
	if err != nil {
		return 0, err
	}
	if v == nil {
		return 0, fmt.Errorf("browser returned no version")
	}
	if major := ParseChromeMajor(v.Product); major > 0 {
		return major, nil
	}
	// Fall back to the reported UA if product parsing fails.
	if major := ParseChromeMajor(v.UserAgent); major > 0 {
		return major, nil
	}
	return 0, fmt.Errorf("could not parse Chrome major from product=%q userAgent=%q", v.Product, v.UserAgent)
}

// userAgentSource describes where a pool's effective user-agent list came from,
// surfaced in diagnostics (#349).
type userAgentSource string

const (
	userAgentSourcePinned   userAgentSource = "pinned"   // operator set user_agents
	userAgentSourceDerived  userAgentSource = "derived"  // from the live browser version
	userAgentSourceDefault  userAgentSource = "default"  // legacy hardcoded fallback
	userAgentSourceUnknown  userAgentSource = "unknown"  // stealth off / not applicable
	userAgentSourceIdentity userAgentSource = "identity" // per-session identity UA
)
