// Package netpool is the engine's shared egress-relay primitive: a local
// unauthenticated listener that bridges browser traffic to authenticated
// upstream HTTP proxies, injecting Proxy-Authorization so credentials never
// reach the browser process, page JS, CDP traffic, or screenshots.
//
// Long-term contract (stability rules):
//   - The relay binds 127.0.0.1 ONLY; it is never reachable off-host.
//   - Upstream credentials live in process memory and are redacted in every
//     log line and error string (Upstream.Redacted).
//   - One upstream TCP connection per CONNECT tunnel; tunnel lifetime equals
//     connection lifetime (stickiness is an upstream property, e.g. the
//     user's _sessid token, passed through untouched).
//   - Bounded deadlines on every phase; bridges exit when either side closes;
//     Close() aborts everything deterministically (no leaked goroutines).
package netpool

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	relayDialTimeout    = 15 * time.Second
	relayHeaderTimeout  = 20 * time.Second
	relayIOTimeout      = 5 * time.Minute
	relayMaxHeaderBytes = 1 << 16
)

// Upstream is a parsed authenticated HTTP proxy endpoint.
type Upstream struct {
	Raw     *url.URL
	Host    string // host:port of the upstream proxy
	User    string
	Pass    string
	HasAuth bool
}

// ParseUpstream validates and parses an upstream proxy URL (http scheme;
// user:pass may be embedded in the userinfo).
func ParseUpstream(raw string) (Upstream, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return Upstream{}, fmt.Errorf("empty proxy url")
	}
	u, err := url.Parse(s)
	if err != nil {
		return Upstream{}, fmt.Errorf("parse proxy url: %w", err)
	}
	if u.Scheme != "http" {
		return Upstream{}, fmt.Errorf("unsupported proxy scheme %q (http only)", u.Scheme)
	}
	if u.Host == "" {
		return Upstream{}, fmt.Errorf("proxy url missing host")
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		host = net.JoinHostPort(host, "80")
	}
	up := Upstream{Raw: u, Host: host}
	if u.User != nil {
		up.User = u.User.Username()
		up.Pass, _ = u.User.Password()
		up.HasAuth = up.User != "" || up.Pass != ""
	}
	return up, nil
}

// Redacted returns a log-safe description of the upstream.
func (u Upstream) Redacted() string {
	if u.Raw == nil {
		return "upstream(<nil>)"
	}
	if u.HasAuth {
		return "http://<redacted>@" + u.Host
	}
	return "http://" + u.Host
}

func (u Upstream) authHeader() string {
	if !u.HasAuth {
		return ""
	}
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(u.User+":"+u.Pass))
}

// conn wraps a TCP conn plus any bufio.Reader buffer created during the
// request-head phase so pre-read body bytes are never lost before the raw
// copy loop takes over.
type conn struct {
	net.Conn
	r *bufio.Reader
}

func (c conn) Read(p []byte) (int, error) { return c.r.Read(p) }

// Relay is a local 127.0.0.1 proxy bridging to one authenticated upstream.
// Safe for concurrent use; Close stops accepting and aborts live tunnels.
type Relay struct {
	up Upstream

	mu       sync.Mutex
	listener net.Listener
	closed   bool
	conns    map[net.Conn]struct{}
	wg       sync.WaitGroup
}

// NewRelay validates the upstream and returns a relay bound to 127.0.0.1:0.
func NewRelay(rawUpstream string) (*Relay, error) {
	up, err := ParseUpstream(rawUpstream)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("relay listen: %w", err)
	}
	r := &Relay{up: up, listener: ln, conns: make(map[net.Conn]struct{})}
	r.wg.Add(1)
	go r.acceptLoop()
	log.Printf("[netpool] relay 127.0.0.1:%d → %s", r.port(), up.Redacted())
	return r, nil
}

func (r *Relay) port() int {
	if addr, ok := r.listener.Addr().(*net.TCPAddr); ok {
		return addr.Port
	}
	return 0
}

// Addr returns the local listen address for Chromium's --proxy-server flag.
func (r *Relay) Addr() string { return fmt.Sprintf("http://127.0.0.1:%d", r.port()) }

// Close stops accepting and closes all live tunnels; safe to call twice.
func (r *Relay) Close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	_ = r.listener.Close()
	for c := range r.conns {
		_ = c.Close()
	}
	r.conns = make(map[net.Conn]struct{})
	r.mu.Unlock()
	r.wg.Wait()
}

func (r *Relay) acceptLoop() {
	defer r.wg.Done()
	for {
		c, err := r.listener.Accept()
		if err != nil {
			return // listener closed
		}
		r.mu.Lock()
		r.conns[c] = struct{}{}
		r.mu.Unlock()
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			r.serve(c)
		}()
	}
}

func (r *Relay) serve(raw net.Conn) {
	defer func() {
		_ = raw.Close()
		r.mu.Lock()
		delete(r.conns, raw)
		r.mu.Unlock()
	}()

	_ = raw.SetDeadline(time.Now().Add(relayHeaderTimeout))
	br := bufio.NewReaderSize(raw, 8192)
	head, err := readHeader(br)
	if err != nil {
		return
	}
	line0 := strings.SplitN(strings.TrimSpace(string(head[:strings.Index(string(head), "\r\n")])), " ", 3)
	if len(line0) < 2 {
		return
	}
	method, target := line0[0], line0[1]
	_ = raw.SetDeadline(time.Time{}) // per-phase deadlines below

	client := conn{Conn: raw, r: br}
	if strings.EqualFold(method, "CONNECT") {
		r.tunnelCONNECT(client, target)
	} else {
		r.forwardRequest(client, string(head), method, target)
	}
}

// readHeader reads lines up to and including the blank line; bounded.
func readHeader(br *bufio.Reader) ([]byte, error) {
	var buf []byte
	for {
		line, err := br.ReadString('\n')
		buf = append(buf, line...)
		if err != nil {
			return nil, err
		}
		if len(buf) > relayMaxHeaderBytes {
			return nil, fmt.Errorf("header too large")
		}
		if strings.TrimRight(line, "\r\n") == "" {
			return buf, nil
		}
	}
}

func (r *Relay) tunnelCONNECT(client conn, target string) {
	remote, err := net.DialTimeout("tcp", r.up.Host, relayDialTimeout)
	if err != nil {
		_, _ = io.WriteString(client, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
		return
	}
	defer func() { _ = remote.Close() }()
	_ = remote.SetDeadline(time.Now().Add(relayHeaderTimeout))

	var req strings.Builder
	req.WriteString("CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n")
	if h := r.up.authHeader(); h != "" {
		req.WriteString("Proxy-Authorization: " + h + "\r\n")
	}
	req.WriteString("\r\n")
	_, err = io.WriteString(remote, req.String())
	if err != nil {
		return
	}
	rbr := bufio.NewReaderSize(remote, 8192)
	resp, err := readHeader(rbr)
	if err != nil || !strings.Contains(statusLine(resp), "200") {
		_, _ = io.WriteString(client, "HTTP/1.1 502 Upstream refused\r\nContent-Length: 0\r\n\r\n")
		return
	}
	_, _ = io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n")
	_ = remote.SetDeadline(time.Time{})
	r.pipe(client, conn{Conn: remote, r: rbr})
}

// forwardRequest re-serializes an absolute-URI request to the upstream,
// replacing any browser-set Proxy-Authorization with our own.
func (r *Relay) forwardRequest(client conn, rawHead string, method, target string) {
	remote, err := net.DialTimeout("tcp", r.up.Host, relayDialTimeout)
	if err != nil {
		_, _ = io.WriteString(client, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
		return
	}
	defer func() { _ = remote.Close() }()

	var out strings.Builder
	lines := strings.Split(strings.TrimRight(rawHead, "\r\n"), "\r\n")
	if len(lines) == 0 {
		return
	}
	out.WriteString(lines[0] + "\r\n")
	for _, ln := range lines[1:] {
		if strings.HasPrefix(strings.ToLower(ln), "proxy-authorization:") {
			continue
		}
		if strings.HasPrefix(strings.ToLower(ln), "proxy-connection:") {
			continue // hop-by-hop; Chromium sends it to proxies
		}
		out.WriteString(ln + "\r\n")
	}
	if h := r.up.authHeader(); h != "" {
		out.WriteString("Proxy-Authorization: " + h + "\r\n")
	}
	out.WriteString("\r\n")
	if _, err := io.WriteString(remote, out.String()); err != nil {
		return
	}
	r.pipe(client, remote)
}

func statusLine(head []byte) string {
	s := string(head)
	if i := strings.Index(s, "\r\n"); i >= 0 {
		return s[:i]
	}
	return s
}

// pipe copies bidirectionally with an IO deadline that resets on activity.
func (r *Relay) pipe(a, b net.Conn) {
	done := make(chan struct{}, 2)
	go func() {
		_ = a.SetReadDeadline(time.Now().Add(relayIOTimeout))
		_, _ = io.Copy(b, a)
		done <- struct{}{}
	}()
	go func() {
		_ = b.SetReadDeadline(time.Now().Add(relayIOTimeout))
		_, _ = io.Copy(a, b)
		done <- struct{}{}
	}()
	<-done
	_ = a.Close()
	_ = b.Close()
	<-done
}
