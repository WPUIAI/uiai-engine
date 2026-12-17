// Package searchtransport gives the engine's search-provider HTTP client a
// coherent Chrome browser fingerprint (#358): a uTLS Chrome ClientHello
// (JA3/JA4 + GREASE) plus Sec-CH-UA client hints and Accept-Language derived
// from the same identity persona (#338), so provider traffic no longer pairs a
// Go TLS handshake with a chrome-claiming — or honestly non-browser — UA.
//
// Before #358 every provider request funnelled through net/http's default
// transport: a distinctive Go JA3/JA4, no client hints, and (for DDG/wikipedia)
// an explicit `uiai-engine/agent-search` UA. Detection systems that weight TLS
// + header coherence classified that as a non-browser client even when the UA
// claimed Chrome. This package makes the provider layer present one coherent
// Chrome persona end to end.
//
// Dependency-light by policy: stdlib + refraction-networking/utls +
// internal/identity (itself stdlib-only). The stdlib-only identity/proxy
// packages never import this one.
package searchtransport

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"sync"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/identity"
	utls "github.com/refraction-networking/utls"
)

// alpnProtocols is the ALPN set a real Chrome offers. Negotiating h2 lets the
// bundled http.Transport engage HTTP/2 (SETTINGS alignment, #358 fix 3) once the
// uTLS connection is adapted to tls.ConnectionState (see utlsConn).
var alpnProtocols = []string{"h2", "http/1.1"}

// dialTimeout bounds the TCP+TLS dial independently of the caller's request
// deadline; searchBody layers its own overall client timeout on top.
const dialTimeout = 10 * time.Second

// uaMajorRE extracts the Chrome/Chromium major version from a UA string. It
// mirrors internal/vision's stealth.go so provider hints and browser-session
// hints (#346) agree on the same major.
var uaMajorRE = regexp.MustCompile(`(?:Chrome|Chromium)/(\d+)`)

// Persona is the coherent browser identity search-provider traffic presents.
// Every field describes the same Chrome major + platform; a mismatch between
// these channels is a standard bot-detection signal (#358, cf. #346 90b).
type Persona struct {
	UserAgent       string
	SecCHUA         string
	SecCHUMobile    string
	SecCHUAPlatform string
	AcceptLanguage  string
}

// defaultPersonaSeed is a fixed seed for the package-default persona. The seed
// only drives cosmetic derivations provider headers never read (hardware,
// WebGL); the Windows-Chrome preset is what makes the bundle coherent.
const defaultPersonaSeed = 1

// DefaultPersona derives a coherent Windows-Chrome persona from the shared
// identity bundles (#338) so provider transport hints stay in lockstep with the
// identities browser sessions present. UAFor(0) uses the engine-wide default
// Chrome major (the #349 convention), keeping search and browser personas on
// the same version.
func DefaultPersona() Persona {
	id := &identity.Identity{
		ID:                "search-default",
		Seed:              defaultPersonaSeed,
		FingerprintPreset: identity.PresetWindows,
	}
	id.Derive()
	ua := id.UAFor(0)
	major := ""
	if m := uaMajorRE.FindStringSubmatch(ua); m != nil {
		major = m[1]
	}
	// Brand set mirrors internal/vision stealth.go (#346) so the engine's
	// provider and browser client hints advertise identical brands. Only the
	// default-sent hints are populated: Chrome withholds Full-Version-List and
	// the high-entropy hints unless the server opts in via Accept-CH.
	secCHUA := `"Not.A/Brand";v="8"`
	if major != "" {
		secCHUA = fmt.Sprintf(`"Not.A/Brand";v="8", "Chromium";v=%q, "Google Chrome";v=%q`, major, major)
	}
	return Persona{
		UserAgent:       ua,
		SecCHUA:         secCHUA,
		SecCHUMobile:    "?0",
		SecCHUAPlatform: fmt.Sprintf("%q", id.Platform()),
		AcceptLanguage:  id.AcceptLanguage(),
	}
}

// utlsConn adapts *utls.UConn to net/http's connectionStater interface.
//
// utls's ConnectionState() returns utls.ConnectionState — its own type — which
// does NOT satisfy http.Transport's `ConnectionState() tls.ConnectionState`
// assertion. Without this adapter pconn.tlsState stays nil, the h2 branch is
// skipped, and the connection silently downgrades to HTTP/1.1 even though ALPN
// negotiated h2. The certificate/version/protocol field types are identical
// between the two structs, so the mapping is direct.
type utlsConn struct {
	*utls.UConn
}

// ConnectionState reports the utls handshake as a stdlib tls.ConnectionState.
func (c utlsConn) ConnectionState() tls.ConnectionState {
	ucs := c.UConn.ConnectionState()
	return tls.ConnectionState{
		Version:                    ucs.Version,
		HandshakeComplete:          ucs.HandshakeComplete,
		DidResume:                  ucs.DidResume,
		CipherSuite:                ucs.CipherSuite,
		ServerName:                 ucs.ServerName,
		NegotiatedProtocol:         ucs.NegotiatedProtocol,
		NegotiatedProtocolIsMutual: ucs.NegotiatedProtocolIsMutual,
		PeerCertificates:           ucs.PeerCertificates,
		VerifiedChains:             ucs.VerifiedChains,
	}
}

// dialUTLS performs the uTLS Chrome handshake for one TLS connection. RootCAs
// is left nil so x509.Verify loads the host root pool (certificates are
// verified, not skipped).
func dialUTLS(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	raw, err := (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	u := utls.UClient(raw, &utls.Config{
		ServerName: host,
		NextProtos: alpnProtocols,
	}, utls.HelloChrome_Auto)
	if err := u.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, err
	}
	return utlsConn{u}, nil
}

// chromeTransport builds the uTLS-backed transport. ForceAttemptHTTP2 is
// required: with a custom TLS dialer http.Transport otherwise stays conservative
// (Issue 14275) and never configures the bundled HTTP/2 round tripper.
func chromeTransport() *http.Transport {
	dialer := &net.Dialer{Timeout: dialTimeout}
	return &http.Transport{
		DialContext:       dialer.DialContext,
		DialTLSContext:    dialUTLS,
		TLSClientConfig:   &tls.Config{NextProtos: alpnProtocols},
		ForceAttemptHTTP2: true,
	}
}

// personaTransport injects the persona's browser headers into any request that
// does not already set them, then delegates to the uTLS transport. Providers
// keep the ability to override a header explicitly; the persona is the
// coherent default, not a straitjacket.
type personaTransport struct {
	base    http.RoundTripper
	persona Persona
}

// RoundTrip implements http.RoundTripper.
func (t personaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	setIfAbsent(r.Header, "User-Agent", t.persona.UserAgent)
	setIfAbsent(r.Header, "Accept-Language", t.persona.AcceptLanguage)
	setIfAbsent(r.Header, "Sec-CH-UA", t.persona.SecCHUA)
	setIfAbsent(r.Header, "Sec-CH-UA-Mobile", t.persona.SecCHUMobile)
	setIfAbsent(r.Header, "Sec-CH-UA-Platform", t.persona.SecCHUAPlatform)
	return t.base.RoundTrip(r)
}

func setIfAbsent(h http.Header, key, val string) {
	if val == "" || h.Get(key) != "" {
		return
	}
	h.Set(key, val)
}

var (
	sharedOnce sync.Once
	sharedRT   http.RoundTripper
)

// RoundTripper returns the process-wide search-provider transport: the default
// coherent Chrome persona over a uTLS Chrome ClientHello. It is safe for
// concurrent use and pools connections across provider calls (the shared
// *http.Transport survives httpboundary.OriginBoundClient's copy).
func RoundTripper() http.RoundTripper {
	sharedOnce.Do(func() {
		sharedRT = personaTransport{base: chromeTransport(), persona: DefaultPersona()}
	})
	return sharedRT
}
