package client

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

func TestConnectTo(t *testing.T) {
	t.Parallel()
	for _, slot := range []string{"gate-a", "gate-b", "gate-c", "gate-d"} {
		for _, protocol := range []string{"tcp", "ws"} {
			t.Run(slot+"/"+protocol, func(t *testing.T) {
				t.Parallel()
				start := func(a *Account, keys *Credentials, dial dialFunc) (*Session, error) {
					return connectTo(t.Context(), slot, protocol, a, keys, 7, dial)
				}
				s, p := handshakeWith(t, slot, protocol, "", start)
				checkLoginOn(t, s, p, "")
				handshakeWith(t, slot, protocol, "signature", start)
				s, p = handshakeWith(t, slot, protocol, "", start)
				checkLoginOn(t, s, p, "plaintext")
			})
		}
	}
}

func TestConnectToInvalid(t *testing.T) {
	t.Parallel()
	noDial := func(context.Context, string, string) (net.Conn, error) {
		t.Fatal("invalid endpoint reached dial")
		return nil, nil
	}
	a := &Account{uid: largeUID, ticket: marker, expires: time.Now().Unix() + 60}
	for _, tc := range []struct{ slot, protocol string }{
		{"", "tcp"}, {"a", "ws"}, {"gate-e", "tcp"}, {"gate-A", "ws"}, {"gate-a:7001", "tcp"},
		{"gate-b/ws", "ws"}, {"gate-c.", "tcp"}, {"gate-d ", "ws"}, {"localhost", "ws"},
		{"gate-a", ""}, {"gate-b", "TCP"}, {"gate-c", "WS"}, {"gate-d", "wss"}, {"gate-a", "tcp\n"},
	} {
		s, err := connectTo(t.Context(), tc.slot, tc.protocol, a, &Credentials{}, 7, noDial)
		if s != nil || !errors.Is(err, ErrMismatch) {
			t.Fatal("invalid endpoint accepted")
		}
	}
	if s, err := connect(t.Context(), Gate(9), a, &Credentials{}, 7, noDial); s != nil || !errors.Is(err, ErrMismatch) {
		t.Fatal("unknown legacy gate accepted")
	}
}

func TestWebSocketUpgrade(t *testing.T) {
	t.Parallel()
	t.Run("101", func(t *testing.T) {
		t.Parallel()
		s, _ := handshake(t, GateB, "")
		if s.UID() != largeUID {
			t.Fatal("upgraded session lost its identity")
		}
		check(t, s.Close())
	})

	for _, tc := range []struct {
		name  string
		reply string
		stall bool
		want  error
	}{
		{"403", "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n", false, ErrRejected},
		{"incomplete 403", "HTTP/1.1 403 Forbidden\r\n", false, ErrTransport},
		{"503", "HTTP/1.1 503 Unavailable\r\nContent-Length: 3\r\n\r\n403", false, ErrTransport},
		{"invalid 101", "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: invalid\r\n\r\n", false, ErrMismatch},
		{"disconnect", "", false, ErrTransport},
		{"timeout", "", true, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				err := failedUpgrade(t, tc.reply, tc.stall)
				if !errors.Is(err, tc.want) || errors.Is(err, ErrRejected) != errors.Is(tc.want, ErrRejected) {
					t.Fatalf("got %v, want %v", err, tc.want)
				}
			})
		})
	}
}

func failedUpgrade(t *testing.T, reply string, stall bool) error {
	t.Helper()
	c, srv := net.Pipe()
	t.Cleanup(func() { check(t, c.Close()); check(t, srv.Close()) })
	check(t, srv.SetDeadline(time.Now().Add(2*time.Second)))
	dial := func(context.Context, string, string) (net.Conn, error) { return c, nil }
	a := &Account{uid: largeUID, ticket: "ticket", expires: time.Now().Unix() + 60}
	done := async(func() error {
		s, err := connect(t.Context(), GateB, a, &Credentials{}, 7, dial)
		if s != nil {
			t.Error("failed upgrade returned a session")
		}
		return err
	})
	req, err := http.ReadRequest(bufio.NewReader(srv))
	check(t, err)
	check(t, req.Body.Close())
	if req.URL.Path != "/ws" || req.Header.Get("Origin") != "http://localhost:7002" {
		t.Fatal("unexpected upgrade request")
	}
	if reply != "" {
		_, err = io.WriteString(srv, reply)
		check(t, err)
	}
	if !stall {
		check(t, srv.Close())
	}
	return <-done
}

func TestObservedTransport(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for _, protocol := range []string{"tcp", "ws"} {
		s, p := handshakeWith(t, "gate-a", protocol, "", func(a *Account, k *Credentials, dial dialFunc) (*Session, error) {
			return openSession(t.Context(), "gate-a", protocol, a, k, 7, dial, true)
		})
		checkLoginOn(t, s, p, "")
		got, peer, id := s.Endpoint()
		if got != protocol || peer != "pipe" || len(id) != 32 || seen[id] {
			t.Fatal("missing transport identity")
		}
		seen[id] = true
	}
}
