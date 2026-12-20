package cloudstack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// DetachKey is the default detach byte for Attach: Ctrl-] (0x1d), the
// same escape telnet uses, so it never collides with shell/claude keys.
const DetachKey byte = 0x1d

// ErrDetached is returned by Attach when the user pressed the detach key.
var ErrDetached = errors.New("detached")

// Size is a terminal size in character cells.
type Size struct {
	Rows int `json:"rows"`
	Cols int `json:"cols"`
}

// AttachOptions configures one PTY attach session.
type AttachOptions struct {
	URL   string // ws(s)://…/v1/sessions/{id}/attach?token=…
	Token string // also sent as Authorization header
	// Stdin is forwarded as binary frames; Stdout receives PTY bytes.
	Stdin  io.Reader
	Stdout io.Writer
	// InitialSize, when non-nil, is sent as a resize message right after
	// connecting; Resize delivers subsequent sizes (SIGWINCH).
	InitialSize *Size
	Resize      <-chan Size
	// DetachKey ends the session locally without touching the remote
	// PTY. 0 disables detaching (Ctrl-C etc. always go to the remote).
	DetachKey byte
	// Dialer overrides the websocket dialer (tests).
	Dialer *websocket.Dialer
}

// resizeMsg is the attach wire's resize control frame (CONTRACT §3).
type resizeMsg struct {
	Type string `json:"type"`
	Rows int    `json:"rows"`
	Cols int    `json:"cols"`
}

// Attach bridges Stdin/Stdout to a remote session PTY until the remote
// closes (returns nil), the user detaches (ErrDetached), ctx is
// cancelled, or an I/O error occurs. Terminal raw mode is the caller's
// job — Attach only moves bytes.
func Attach(ctx context.Context, opts AttachOptions) error {
	d := opts.Dialer
	if d == nil {
		d = &websocket.Dialer{HandshakeTimeout: 20 * time.Second, Proxy: http.ProxyFromEnvironment}
	}
	hdr := http.Header{}
	if opts.Token != "" {
		hdr.Set("Authorization", "Bearer "+opts.Token)
	}
	conn, resp, err := d.DialContext(ctx, opts.URL, hdr)
	if err != nil {
		if resp != nil {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			_ = resp.Body.Close()
			return fmt.Errorf("attach: %w (HTTP %d: %s)", err, resp.StatusCode, bytes.TrimSpace(b))
		}
		return fmt.Errorf("attach: %w", err)
	}
	defer conn.Close()

	var wmu sync.Mutex
	write := func(typ int, data []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		return conn.WriteMessage(typ, data)
	}
	sendResize := func(s Size) error {
		if s.Rows <= 0 || s.Cols <= 0 {
			return nil
		}
		b, _ := json.Marshal(resizeMsg{Type: "resize", Rows: s.Rows, Cols: s.Cols})
		return write(websocket.TextMessage, b)
	}
	if opts.InitialSize != nil {
		if err := sendResize(*opts.InitialSize); err != nil {
			return err
		}
	}

	done := make(chan error, 3)

	// Remote → local.
	go func() {
		for {
			typ, data, err := conn.ReadMessage()
			if err != nil {
				if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
					done <- nil
				} else {
					done <- err
				}
				return
			}
			if typ == websocket.TextMessage && isControlFrame(data) {
				continue
			}
			if _, err := opts.Stdout.Write(data); err != nil {
				done <- err
				return
			}
		}
	}()

	// Local → remote.
	if opts.Stdin != nil {
		go func() {
			buf := make([]byte, 4096)
			for {
				n, err := opts.Stdin.Read(buf)
				if n > 0 {
					chunk := buf[:n]
					if opts.DetachKey != 0 {
						if i := bytes.IndexByte(chunk, opts.DetachKey); i >= 0 {
							if i > 0 {
								_ = write(websocket.BinaryMessage, append([]byte(nil), chunk[:i]...))
							}
							done <- ErrDetached
							return
						}
					}
					if werr := write(websocket.BinaryMessage, append([]byte(nil), chunk...)); werr != nil {
						done <- werr
						return
					}
				}
				if err != nil {
					if errors.Is(err, io.EOF) {
						done <- nil
					} else {
						done <- err
					}
					return
				}
			}
		}()
	}

	// Resizes.
	if opts.Resize != nil {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case s, ok := <-opts.Resize:
					if !ok {
						return
					}
					if err := sendResize(s); err != nil {
						done <- err
						return
					}
				}
			}
		}()
	}

	select {
	case <-ctx.Done():
		err = ctx.Err()
	case err = <-done:
	}
	wmu.Lock()
	_ = conn.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, "chief detach"),
		time.Now().Add(time.Second))
	wmu.Unlock()
	return err
}

// isControlFrame reports whether a text frame is a JSON control message
// ({"type": …}) rather than terminal output.
func isControlFrame(data []byte) bool {
	t := bytes.TrimSpace(data)
	if len(t) == 0 || t[0] != '{' {
		return false
	}
	var m struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(t, &m) == nil && m.Type != ""
}
