package netpool

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// mockUpstream is an HTTP proxy that requires Proxy-Authorization, records
// what it serves, and can answer with a canned body for virtual targets.
type mockUpstream struct {
	ln        net.Listener
	wantAuth  string
	mu        sync.Mutex
	authSeen  []string
	connects  []string
	requests  []string
	closeOnce sync.Once
}

func newMockUpstream(t *testing.T, user, pass string) *mockUpstream {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("mock listen: %v", err)
	}
	m := &mockUpstream{
		ln:       ln,
		wantAuth: "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass)),
	}
	go m.serve()
	t.Cleanup(func() { m.closeOnce.Do(func() { _ = ln.Close() }) })
	return m
}

func (m *mockUpstream) addr() string { return m.ln.Addr().String() }

func (m *mockUpstream) serve() {
	for {
		c, err := m.ln.Accept()
		if err != nil {
			return
		}
		go m.handle(c)
	}
}

func (m *mockUpstream) handle(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReaderSize(c, 8192)
	var head []byte
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		head = append(head, line...)
		if strings.TrimRight(line, "\r\n") == "" {
			break
		}
	}
	h := string(head)
	var auth string
	for _, ln := range strings.Split(strings.TrimRight(h, "\r\n"), "\r\n") {
		if strings.HasPrefix(strings.ToLower(ln), "proxy-authorization:") {
			auth = strings.TrimSpace(strings.SplitN(ln, ":", 2)[1])
		}
	}
	firstLine := strings.SplitN(strings.TrimSpace(h[:strings.Index(h, "\r\n")]), " ", 3)
	if len(firstLine) < 2 {
		return
	}
	m.mu.Lock()
	m.authSeen = append(m.authSeen, auth)
	m.mu.Unlock()

	if strings.EqualFold(firstLine[0], "CONNECT") {
		m.mu.Lock()
		m.connects = append(m.connects, firstLine[1])
		m.mu.Unlock()
		if auth != m.wantAuth {
			_, _ = io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\nContent-Length: 0\r\n\r\n")
			return
		}
		_, _ = io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
		_, _ = io.Copy(io.Discard, c)
		return
	}
	m.mu.Lock()
	m.requests = append(m.requests, firstLine[1])
	m.mu.Unlock()
	if auth != m.wantAuth {
		_, _ = io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\nContent-Length: 0\r\n\r\n")
		return
	}
	body := "MOCK-UPSTREAM-AUTH-OK target=" + firstLine[1]
	_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: "+fmt.Sprint(len(body))+"\r\nConnection: close\r\n\r\n"+body)
}

func (m *mockUpstream) countAuth() (ok, bad int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, a := range m.authSeen {
		if a == m.wantAuth {
			ok++
		} else {
			bad++
		}
	}
	return
}

func TestRelayForwardsAbsoluteURIWithAuth(t *testing.T) {
	mock := newMockUpstream(t, "testuser", "testpass")
	r, err := NewRelay("http://testuser:testpass@" + mock.addr())
	if err != nil {
		t.Fatalf("relay: %v", err)
	}
	defer r.Close()

	resp, err := simpleProxyGet(r.Addr(), "http://virtual.target.example/echo")
	if err != nil {
		t.Fatalf("get through relay: %v", err)
	}
	if !strings.Contains(resp, "MOCK-UPSTREAM-AUTH-OK") {
		t.Fatalf("unexpected body: %q", resp)
	}
	ok, bad := mock.countAuth()
	if ok == 0 || bad > 0 {
		t.Fatalf("auth counts ok=%d bad=%d", ok, bad)
	}
}

func TestRelayWrongCredentialsRejectedByUpstream(t *testing.T) {
	mock := newMockUpstream(t, "right", "creds")
	r, err := NewRelay("http://wrong:creds@" + mock.addr())
	if err != nil {
		t.Fatalf("relay: %v", err)
	}
	defer r.Close()

	resp, err := simpleProxyGet(r.Addr(), "http://virtual.target.example/echo")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !strings.Contains(resp, "407") && !strings.Contains(resp, "Bad") {
		t.Fatalf("expected upstream rejection, got: %q", resp)
	}
}

func TestParseUpstreamAndRedaction(t *testing.T) {
	up, err := ParseUpstream("http://secretuser:secretpass@gw.example.com:823")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !up.HasAuth || up.User != "secretuser" || up.Host != "gw.example.com:823" {
		t.Fatalf("bad parse: %+v", up)
	}
	red := up.Redacted()
	if strings.Contains(red, "secretuser") || strings.Contains(red, "secretpass") {
		t.Fatalf("redaction leak: %s", red)
	}
	if _, err := ParseUpstream("socks5://x"); err == nil {
		t.Fatal("expected scheme rejection")
	}
	if _, err := ParseUpstream(""); err == nil {
		t.Fatal("expected empty rejection")
	}
}

func TestRelayCloseIsDeterministic(t *testing.T) {
	mock := newMockUpstream(t, "u", "p")
	r, err := NewRelay("http://u:p@" + mock.addr())
	if err != nil {
		t.Fatalf("relay: %v", err)
	}
	_ = mock
	done := make(chan struct{})
	go func() {
		r.Close()
		r.Close() // idempotent
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Close hung")
	}
}

// simpleProxyGet issues a raw absolute-URI GET through the proxy at addr.
func simpleProxyGet(addr, target string) (string, error) {
	host, port, _ := net.SplitHostPort(strings.TrimPrefix(addr, "http://"))
	d := net.Dialer{Timeout: 5 * time.Second}
	c, err := d.Dial("tcp", net.JoinHostPort(host, port))
	if err != nil {
		return "", err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	req := "GET " + target + " HTTP/1.1\r\nHost: virtual.target.example\r\n\r\n"
	if _, err := io.WriteString(c, req); err != nil {
		return "", err
	}
	buf, err := io.ReadAll(io.LimitReader(c, 1<<20))
	return string(buf), err
}
