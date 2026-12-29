package server

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"os"
	"strings"

	"github.com/go-kratos/kratos/v3/middleware"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// Callers restricts direct peers on an isolated network. Upstream services
// still authorize the message and audience.
type Callers struct{ allowed map[netip.Addr]bool }

func NewCallers() (*Callers, error) {
	return ParseCallers(os.Getenv("PANTHEON_BROADCAST_CALLERS"))
}

func ParseCallers(raw string) (*Callers, error) {
	c := &Callers{allowed: make(map[netip.Addr]bool)}
	for item := range strings.SplitSeq(raw, ",") {
		ip, err := netip.ParseAddr(item)
		if ip.Zone() != "" {
			return nil, errors.New("unexpected publisher address zone")
		}
		ip = ip.Unmap()
		if err != nil || (!ip.IsGlobalUnicast() && !ip.IsLoopback()) || c.allowed[ip] {
			return nil, errors.New("invalid PANTHEON_BROADCAST_CALLERS")
		}
		c.allowed[ip] = true
	}
	return c, nil
}

func (c *Callers) accepts(addr string) bool {
	peerAddr, err := netip.ParseAddrPort(addr)
	return err == nil && peerAddr.Addr().Zone() == "" && c != nil && c.allowed[peerAddr.Addr().Unmap()]
}

func (c *Callers) http(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !c.accepts(r.RemoteAddr) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (c *Callers) unary(next middleware.Handler) middleware.Handler {
	return func(ctx context.Context, req any) (any, error) {
		p, ok := peer.FromContext(ctx)
		if !ok || p.Addr == nil || !c.accepts(p.Addr.String()) {
			return nil, status.Error(codes.PermissionDenied, "publisher not allowed")
		}
		return next(ctx, req)
	}
}
