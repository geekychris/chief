package cloudstack

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// AttachProxy is a loopback WebSocket relay for session attach. It lets a
// webview (chief-ui) talk to a cloud_stack session PTY without ever seeing
// the endpoint's bearer token: the Go side registers an upstream attach
// URL + token and hands the page an unguessable ws://127.0.0.1:<port>/…
// ticket URL; the relay dials upstream with the token and copies frames
// both ways unchanged (binary = PTY bytes, text = resize control).
//
// Tickets are reusable until they expire so the page can reconnect after a
// drop; each connection dials upstream afresh (cloud_stack replays recent
// output on connect).
type AttachProxy struct {
	// TTL bounds how long a ticket accepts new connections (default 15m).
	TTL time.Duration
	// Dialer overrides the upstream dialer (tests).
	Dialer *websocket.Dialer

	mu      sync.Mutex
	ln      net.Listener
	srv     *http.Server
	tickets map[string]proxyTicket
}

type proxyTicket struct {
	upstream string
	token    string
	expires  time.Time
}

// Start listens on 127.0.0.1 (random port) if not already listening.
func (p *AttachProxy) Start() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ln != nil {
		return nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	p.ln = ln
	if p.tickets == nil {
		p.tickets = map[string]proxyTicket{}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/attach/", p.serveAttach)
	p.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = p.srv.Serve(ln) }()
	return nil
}

// Close stops the listener and drops live relays.
func (p *AttachProxy) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.srv == nil {
		return nil
	}
	err := p.srv.Close()
	p.srv, p.ln = nil, nil
	return err
}

// Addr is the listening address ("" before Start).
func (p *AttachProxy) Addr() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ln == nil {
		return ""
	}
	return p.ln.Addr().String()
}

func (p *AttachProxy) ttl() time.Duration {
	if p.TTL > 0 {
		return p.TTL
	}
	return 15 * time.Minute
}

// Register starts the proxy if needed and returns a loopback ws:// URL
// that relays to upstream (a ws(s):// attach URL) authenticated with token.
func (p *AttachProxy) Register(upstream, token string) (string, error) {
	if !strings.HasPrefix(upstream, "ws://") && !strings.HasPrefix(upstream, "wss://") {
		return "", fmt.Errorf("attach proxy: upstream must be ws:// or wss://, got %q", upstream)
	}
	if err := p.Start(); err != nil {
		return "", err
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	id := hex.EncodeToString(b)
	now := time.Now()
	p.mu.Lock()
	for k, t := range p.tickets {
		if now.After(t.expires) {
			delete(p.tickets, k)
		}
	}
	p.tickets[id] = proxyTicket{upstream: upstream, token: token, expires: now.Add(p.ttl())}
	addr := p.ln.Addr().String()
	p.mu.Unlock()
	return "ws://" + addr + "/attach/" + id, nil
}

func (p *AttachProxy) lookup(id string) (proxyTicket, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.tickets[id]
	if !ok || time.Now().After(t.expires) {
		return proxyTicket{}, false
	}
	return t, true
}

var proxyUpgrader = websocket.Upgrader{
	ReadBufferSize:  32 << 10,
	WriteBufferSize: 32 << 10,
	// The ticket in the path is the credential; the webview's origin
	// (wails://wails, http://wails.localhost) varies by platform/build.
	CheckOrigin: func(*http.Request) bool { return true },
}

func (p *AttachProxy) serveAttach(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/attach/")
	t, ok := p.lookup(id)
	if !ok {
		http.Error(w, "unknown or expired attach ticket", http.StatusNotFound)
		return
	}
	d := p.Dialer
	if d == nil {
		d = &websocket.Dialer{HandshakeTimeout: 20 * time.Second, Proxy: http.ProxyFromEnvironment}
	}
	hdr := http.Header{}
	if t.token != "" {
		hdr.Set("Authorization", "Bearer "+t.token)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	up, resp, err := d.DialContext(ctx, t.upstream, hdr)
	cancel()
	if err != nil {
		msg := err.Error()
		status := http.StatusBadGateway
		if resp != nil {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			_ = resp.Body.Close()
			msg = fmt.Sprintf("upstream HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
		}
		// Upgrade anyway so the page gets a readable close reason (a
		// failed handshake is opaque to browser WebSocket code).
		down, uerr := proxyUpgrader.Upgrade(w, r, nil)
		if uerr != nil {
			http.Error(w, msg, status)
			return
		}
		_ = down.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(4502, clipReason("attach failed: "+msg)), time.Now().Add(time.Second))
		_ = down.Close()
		return
	}
	defer up.Close()
	down, err := proxyUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer down.Close()
	relay(down, up)
}

// relay copies messages both ways until either side closes, then passes
// the close on to the other side.
func relay(a, b *websocket.Conn) {
	errc := make(chan error, 2)
	pipe := func(dst, src *websocket.Conn) {
		for {
			typ, data, err := src.ReadMessage()
			if err != nil {
				code, text := websocket.CloseNormalClosure, ""
				var ce *websocket.CloseError
				if errors.As(err, &ce) {
					code, text = ce.Code, ce.Text
					if code == websocket.CloseNoStatusReceived || code == websocket.CloseAbnormalClosure {
						code = websocket.CloseNormalClosure
					}
				}
				_ = dst.WriteControl(websocket.CloseMessage,
					websocket.FormatCloseMessage(code, clipReason(text)), time.Now().Add(time.Second))
				errc <- err
				return
			}
			if err := dst.WriteMessage(typ, data); err != nil {
				errc <- err
				return
			}
		}
	}
	go pipe(a, b)
	go pipe(b, a)
	<-errc
}

// clipReason keeps a close reason within the 123-byte control-frame limit.
func clipReason(s string) string {
	if len(s) > 120 {
		return s[:120]
	}
	return s
}
