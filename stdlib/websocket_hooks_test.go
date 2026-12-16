package stdlib_test

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/wsproto"
	"github.com/go-quickjs/go-quickjs/stdlib"
)

// wsEcho is a server that opens a socket, sends one message saying which of
// the request's headers it saw, and closes it.
func wsEcho(t *testing.T, tlsServer bool) *httptest.Server {
	t.Helper()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		said := fmt.Sprintf("auth=%s cookie=%s protocol=%s",
			r.Header.Get("Authorization"), r.Header.Get("Cookie"),
			r.Header.Get("Sec-WebSocket-Protocol"))
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		fmt.Fprintf(brw, "HTTP/1.1 101 Switching Protocols\r\n"+
			"Upgrade: websocket\r\nConnection: Upgrade\r\n"+
			"Sec-WebSocket-Accept: %s\r\n", wsproto.Accept(r.Header.Get("Sec-WebSocket-Key")))
		if p := r.Header.Get("Sec-WebSocket-Protocol"); p != "" {
			fmt.Fprintf(brw, "Sec-WebSocket-Protocol: %s\r\n", strings.Split(p, ",")[0])
		}
		brw.WriteString("\r\n")
		brw.Flush()
		ws := wsproto.NewConn(conn, brw.Reader, false, 0)
		ws.WriteMessage(wsproto.OpText, []byte(said))
		ws.SendClose(1000, "done")
		for {
			op, _, err := ws.ReadMessage()
			if err != nil || op == wsproto.OpClose {
				return
			}
		}
	})
	var srv *httptest.Server
	if tlsServer {
		srv = httptest.NewTLSServer(h)
	} else {
		srv = httptest.NewServer(h)
	}
	t.Cleanup(srv.Close)
	return srv
}

// A host dials the socket's connection itself, and gives the request that
// opens it headers the script never sees: the connection goes where the host
// says, whatever the URL's name resolves to, while TLS still checks the
// certificate against the URL's name.
func TestWebSocketHostDialsAndAddsHeaders(t *testing.T) {
	t.Parallel()
	srv := wsEcho(t, true)
	roots := srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs

	var mu sync.Mutex
	var dialed, asked []string
	out, errOut := run(t, stdlib.Config{
		Sockets: &stdlib.WebSockets{
			Allow: func(target *url.URL) error {
				if target.Hostname() != "example.com" {
					return errors.New("not there")
				}
				return nil
			},
			TLS: &tls.Config{RootCAs: roots},
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				mu.Lock()
				dialed = append(dialed, network+" "+address)
				mu.Unlock()
				var d net.Dialer
				return d.DialContext(ctx, network, srv.Listener.Addr().String())
			},
			HandshakeHeader: func(ctx context.Context, target *url.URL) (http.Header, error) {
				mu.Lock()
				asked = append(asked, target.String())
				mu.Unlock()
				return http.Header{
					"Authorization": {"Bearer secret"},
					"Cookie":        {"session=1"},
				}, nil
			},
		},
	}, `
		const ws = new WebSocket("wss://example.com/events", ["chat", "other"])
		ws.onopen = () => console.log("open", ws.protocol)
		ws.onmessage = (e) => console.log(e.data)
		ws.onclose = (e) => console.log("closed", e.code, e.wasClean)
	`)
	want := "open chat\nauth=Bearer secret cookie=session=1 protocol=chat, other\nclosed 1000 true"
	if out != want {
		t.Errorf("out =\n%s\nwant\n%s\nstderr: %s", out, want, errOut)
	}
	if got := strings.Join(dialed, ";"); got != "tcp example.com:443" {
		t.Errorf("dialed %q, want the URL's host and port", got)
	}
	if got := strings.Join(asked, ";"); got != "wss://example.com/events" {
		t.Errorf("headers asked for %q", got)
	}
}

// Without a dialer of its own, a host's headers still go with a ws socket.
func TestWebSocketHandshakeHeaderWithoutDialer(t *testing.T) {
	t.Parallel()
	srv := wsEcho(t, false)
	out, errOut := run(t, stdlib.Config{
		Sockets: &stdlib.WebSockets{
			Allow: func(*url.URL) error { return nil },
			HandshakeHeader: func(context.Context, *url.URL) (http.Header, error) {
				return http.Header{"Authorization": {"Basic abc"}}, nil
			},
		},
	}, `
		const ws = new WebSocket("`+strings.Replace(srv.URL, "http", "ws", 1)+`/feed")
		ws.onmessage = (e) => console.log(e.data)
		ws.onclose = (e) => console.log("closed", e.code)
	`)
	want := "auth=Basic abc cookie= protocol=\nclosed 1000"
	if out != want {
		t.Errorf("out =\n%s\nwant\n%s\nstderr: %s", out, want, errOut)
	}
}

// What a host's headers may not say fails the open before anything is
// dialled, as an error from the host's callbacks does: the script sees a
// socket that could not be opened.
func TestWebSocketHandshakeHeaderRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		header http.Header
		err    error
	}{
		{"protocol's own", http.Header{"Sec-WebSocket-Protocol": {"chat"}}, nil},
		{"host", http.Header{"host": {"elsewhere"}}, nil},
		{"connection", http.Header{"Connection": {"close"}}, nil},
		{"length", http.Header{"Content-Length": {"5"}}, nil},
		{"line break", http.Header{"X-Note": {"a\r\nX-Other: b"}}, nil},
		{"not a token", http.Header{"Bad Name": {"x"}}, nil},
		{"host's error", nil, errors.New("no credential for that")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var dialled bool
			var mu sync.Mutex
			out, _ := run(t, stdlib.Config{
				Sockets: &stdlib.WebSockets{
					Allow: func(*url.URL) error { return nil },
					DialContext: func(context.Context, string, string) (net.Conn, error) {
						mu.Lock()
						dialled = true
						mu.Unlock()
						return nil, errors.New("should not be dialled")
					},
					HandshakeHeader: func(context.Context, *url.URL) (http.Header, error) {
						return tc.header, tc.err
					},
				},
			}, `
				const ws = new WebSocket("ws://example.com/feed")
				ws.onerror = () => console.log("error event")
				ws.onclose = (e) => console.log("closed", e.code, e.wasClean)
			`)
			if want := "error event\nclosed 1006 false"; out != want {
				t.Errorf("out = %q, want %q", out, want)
			}
			mu.Lock()
			defer mu.Unlock()
			if dialled {
				t.Error("the connection was dialled")
			}
		})
	}
}

// A dialer's error, or a connection it does not make, fails the open.
func TestWebSocketDialContextFails(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"error", errors.New("policy says no")},
		{"no connection", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, _ := run(t, stdlib.Config{
				Sockets: &stdlib.WebSockets{
					Allow: func(*url.URL) error { return nil },
					DialContext: func(context.Context, string, string) (net.Conn, error) {
						return nil, tc.err
					},
				},
			}, `
				const ws = new WebSocket("wss://example.com/feed")
				ws.onerror = () => console.log("error event")
				ws.onclose = (e) => console.log("closed", e.code)
			`)
			if want := "error event\nclosed 1006"; out != want {
				t.Errorf("out = %q, want %q", out, want)
			}
		})
	}
}
