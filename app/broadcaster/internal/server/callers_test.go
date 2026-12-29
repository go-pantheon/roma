package server

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

func TestPublisherAddresses(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"", "10.0.0.1,", "0.0.0.0", "::", "10.0.0.0/8", "224.0.0.1", "bad", "192.0.2.8,::ffff:192.0.2.8", "fe80::1%lo0", "::ffff:192.0.2.1%lo0"} {
		_, err := ParseCallers(bad)
		require.Error(t, err, bad)
	}
	c, err := ParseCallers("192.0.2.8,2001:db8::1")
	require.NoError(t, err)
	for _, origin := range []string{"192.0.2.8:8080", "[::ffff:192.0.2.8]:443", "[2001:db8::1]:8080"} {
		require.True(t, c.accepts(origin))
	}
	for _, raw := range []string{"", "127.0.0.1:80", "[::1]:123", "bad"} {
		req := httptest.NewRequestWithContext(t.Context(), "POST", "/broadcast", nil)
		req.RemoteAddr = raw
		req.Header.Set("X-Forwarded-For", "192.0.2.8")
		w := httptest.NewRecorder()
		c.http(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("unexpected call") })).ServeHTTP(w, req)
		require.Equal(t, http.StatusForbidden, w.Code)
	}
	denied := c.unary(func(context.Context, any) (any, error) { t.Fatal("unexpected call"); return nil, nil })
	ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs("x-forwarded-for", "192.0.2.8"))
	for _, src := range []context.Context{ctx, peer.NewContext(ctx, &peer.Peer{Addr: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 9), Port: 80}})} {
		_, err := denied(src, nil)
		require.Equal(t, codes.PermissionDenied, status.Code(err))
	}
}
