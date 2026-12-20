package cloudstack

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestAttachProxyRelaysWithToken(t *testing.T) {
	gotAuth := make(chan string, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth <- r.Header.Get("Authorization")
		u := websocket.Upgrader{}
		c, err := u.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.WriteMessage(websocket.BinaryMessage, []byte("replay$ "))
		for {
			typ, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			// Echo with the frame type so the test sees both kinds survive.
			prefix := "bin:"
			if typ == websocket.TextMessage {
				prefix = "txt:"
			}
			_ = c.WriteMessage(websocket.BinaryMessage, append([]byte(prefix), data...))
		}
	}))
	defer up.Close()

	p := &AttachProxy{}
	defer p.Close()
	client := New("home", up.URL, "sekrit")
	upstream, err := client.AttachURL("ses_1")
	if err != nil {
		t.Fatal(err)
	}
	local, err := p.Register(upstream, "sekrit")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(local, "ws://127.0.0.1:") || strings.Contains(local, "sekrit") {
		t.Fatalf("local url %q must be loopback and token-free", local)
	}
	c, _, err := websocket.DefaultDialer.Dial(local, http.Header{"Origin": {"wails://wails"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if a := <-gotAuth; a != "Bearer sekrit" {
		t.Fatalf("upstream auth %q", a)
	}
	read := func() string {
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		typ, data, err := c.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		if typ != websocket.BinaryMessage {
			t.Fatalf("type %d", typ)
		}
		return string(data)
	}
	if got := read(); got != "replay$ " {
		t.Fatalf("replay %q", got)
	}
	_ = c.WriteMessage(websocket.BinaryMessage, []byte("ls\r"))
	if got := read(); got != "bin:ls\r" {
		t.Fatalf("echo %q", got)
	}
	_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"resize","rows":40,"cols":120}`))
	if got := read(); got != `txt:{"type":"resize","rows":40,"cols":120}` {
		t.Fatalf("resize %q", got)
	}
}

func TestAttachProxyRejectsUnknownTicketAndReportsUpstreamFailure(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
	}))
	defer up.Close()
	p := &AttachProxy{}
	defer p.Close()
	if _, err := p.Register("http://x", "t"); err == nil {
		t.Fatal("non-ws upstream must be refused")
	}
	local, err := p.Register("ws"+strings.TrimPrefix(up.URL, "http")+"/v1/sessions/s/attach", "bad")
	if err != nil {
		t.Fatal(err)
	}
	if _, resp, err := websocket.DefaultDialer.Dial(local[:strings.LastIndex(local, "/")+1]+"nope", nil); err == nil || resp == nil || resp.StatusCode != 404 {
		t.Fatalf("unknown ticket: %v %v", resp, err)
	}
	c, _, err := websocket.DefaultDialer.Dial(local, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _, err = c.ReadMessage()
	ce, ok := err.(*websocket.CloseError)
	if !ok || ce.Code != 4502 || !strings.Contains(ce.Text, "401") {
		t.Fatalf("want 4502 close with upstream status, got %v", err)
	}
}

func TestAttachProxyTicketExpires(t *testing.T) {
	p := &AttachProxy{TTL: time.Millisecond}
	defer p.Close()
	local, err := p.Register("ws://127.0.0.1:1/x", "")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if _, resp, err := websocket.DefaultDialer.Dial(local, nil); err == nil || resp == nil || resp.StatusCode != 404 {
		t.Fatalf("expired ticket must 404: %v", err)
	}
}
