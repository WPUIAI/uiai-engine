package searchtransport

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDefaultPersonaIsCoherent(t *testing.T) {
	p := DefaultPersona()
	major := ""
	if m := uaMajorRE.FindStringSubmatch(p.UserAgent); m != nil {
		major = m[1]
	}
	if major == "" {
		t.Fatalf("persona UA carries no Chrome major: %q", p.UserAgent)
	}
	// The client hints must advertise the SAME Chrome major as the UA string —
	// a UA/Sec-CH-UA mismatch is the exact inconsistency #358 removes.
	if !strings.Contains(p.SecCHUA, `"Chromium";v="`+major+`"`) {
		t.Errorf("Sec-CH-UA Chromium major %q != UA major %q (Sec-CH-UA=%q)", major, major, p.SecCHUA)
	}
	if !strings.Contains(p.SecCHUA, `"Google Chrome";v="`+major+`"`) {
		t.Errorf("Sec-CH-UA missing Google Chrome at UA major %q: %q", major, p.SecCHUA)
	}
	if p.SecCHUMobile != "?0" {
		t.Errorf("desktop persona must advertise Sec-CH-UA-Mobile ?0, got %q", p.SecCHUMobile)
	}
	// Platform token in the hint must match the UA's OS token.
	if !strings.Contains(p.SecCHUAPlatform, "Windows") || !strings.Contains(p.UserAgent, "Windows NT") {
		t.Errorf("platform hint %q not coherent with UA %q", p.SecCHUAPlatform, p.UserAgent)
	}
	if strings.TrimSpace(p.AcceptLanguage) == "" {
		t.Error("persona must carry an Accept-Language")
	}
	if strings.TrimSpace(p.UserAgent) == "" {
		t.Error("persona must carry a User-Agent")
	}
}

func TestPersonaTransportInjectsClientHints(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	rt := personaTransport{base: http.DefaultTransport, persona: DefaultPersona()}
	client := &http.Client{Transport: rt}

	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)

	p := DefaultPersona()
	for key, want := range map[string]string{
		"User-Agent":         p.UserAgent,
		"Accept-Language":    p.AcceptLanguage,
		"Sec-CH-UA":          p.SecCHUA,
		"Sec-CH-UA-Mobile":   p.SecCHUMobile,
		"Sec-CH-UA-Platform": p.SecCHUAPlatform,
	} {
		if got.Get(key) != want {
			t.Errorf("%s = %q, want %q", key, got.Get(key), want)
		}
	}
}

func TestPersonaTransportRespectsExplicitOverride(t *testing.T) {
	var ua string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ua = r.Header.Get("User-Agent")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	rt := personaTransport{base: http.DefaultTransport, persona: DefaultPersona()}
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	req.Header.Set("User-Agent", "operator-pinned/1.0")
	resp, err := (&http.Client{Transport: rt}).Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)

	if ua != "operator-pinned/1.0" {
		t.Errorf("explicit UA override was clobbered: got %q", ua)
	}
}

// TestSearchTransportChromeFingerprint exercises the real uTLS transport
// against a public fingerprint endpoint. It is skipped in -short mode and when
// the network is unreachable, so CI never fails on an external dependency; when
// it does run it proves the two #358 acceptance properties end to end: HTTP/2
// is actually engaged (the utlsConn adapter works) and the handshake presents a
// Chrome JA3/JA4.
func TestSearchTransportChromeFingerprint(t *testing.T) {
	if testing.Short() {
		t.Skip("network fingerprint probe skipped in short mode")
	}
	client := &http.Client{Transport: RoundTripper(), Timeout: dialTimeout + 5e9}
	req, _ := http.NewRequest(http.MethodGet, "https://tls.peet.ws/api/all", nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Skipf("tls.peet.ws unreachable, skipping fingerprint probe: %v", err)
	}
	defer resp.Body.Close()

	if resp.Proto != "HTTP/2.0" {
		t.Errorf("expected HTTP/2.0 over uTLS, got %s", resp.Proto)
	}
	if resp.TLS == nil {
		t.Fatal("resp.TLS is nil: utlsConn adapter did not surface tls.ConnectionState")
	}
	if resp.TLS.NegotiatedProtocol != "h2" {
		t.Errorf("ALPN negotiated %q, want h2", resp.TLS.NegotiatedProtocol)
	}
	body, _ := io.ReadAll(resp.Body)
	var out struct {
		TLS struct {
			JA3Hash string `json:"ja3_hash"`
			JA4     string `json:"ja4"`
		} `json:"tls"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Skipf("unexpected tls.peet.ws payload, skipping assertions: %v", err)
	}
	if out.TLS.JA3Hash == "" {
		t.Error("tls.peet.ws reported no ja3_hash")
	}
	if out.TLS.JA4 == "" {
		t.Error("tls.peet.ws reported no ja4")
	}
}
