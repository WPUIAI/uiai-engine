package browserprofile

// Transparent authenticated-proxy support: profiles whose network.proxy_server
// URL embeds user:pass are bridged through a local internal/netpool relay so
// Chromium only ever sees 127.0.0.1 — credentials never reach the browser
// process, its flags, CDP traffic, logs, or page JS.
//
// Rotation semantics stay upstream-owned (e.g. DataImpulse: the plain username
// rotates exit IPs per request; an embedded _sessid token pins stickiness),
// which keeps this layer a pure transport bridge.

import (
	"fmt"
	"net/url"
	"strings"
	"sync"

	"github.com/WPUIAI/uiai-engine/internal/netpool"
)

var (
	relayMu    sync.Mutex
	relayByKey = map[string]*netpool.Relay{}
)

// relayAddrFor returns the Chromium --proxy-server value for a configured
// upstream. Credentialed URLs get a process-lifetime local relay; plain URLs
// pass through untouched (previous behavior).
func relayAddrFor(rawProxy string) (string, error) {
	raw := strings.TrimSpace(rawProxy)
	if raw == "" {
		return "", fmt.Errorf("empty proxy_server")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse proxy_server: %w", err)
	}
	if u.User == nil {
		return raw, nil // no embedded credentials: direct upstream as before
	}
	relayMu.Lock()
	defer relayMu.Unlock()
	if r, ok := relayByKey[raw]; ok {
		return r.Addr(), nil
	}
	r, err := netpool.NewRelay(raw)
	if err != nil {
		return "", fmt.Errorf("proxy relay for profile: %w", err)
	}
	relayByKey[raw] = r
	return r.Addr(), nil
}

// CloseProfileRelays shuts down every profile proxy relay (engine shutdown).
func CloseProfileRelays() {
	relayMu.Lock()
	defer relayMu.Unlock()
	for k, r := range relayByKey {
		r.Close()
		delete(relayByKey, k)
	}
}
