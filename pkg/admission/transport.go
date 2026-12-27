package admission

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-kratos/kratos/v3/middleware"
	player "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	room "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

var (
	errUnavailable = status.Error(codes.Unavailable, "service not accepting requests")
	errRejected    = &admissionRejectedError{st: status.New(codes.Unavailable, "service not accepting requests")}
	errClosed      = &admissionClosedError{st: status.New(codes.Unavailable, "service not accepting requests")}
)

type admissionRejectedError struct{ st *status.Status }

func (e *admissionRejectedError) Error() string              { return e.st.Err().Error() }
func (e *admissionRejectedError) GRPCStatus() *status.Status { return e.st }
func (e *admissionRejectedError) Unwrap() error              { return errUnavailable }

type admissionClosedError struct{ st *status.Status }

func (e *admissionClosedError) Error() string              { return e.st.Err().Error() }
func (e *admissionClosedError) GRPCStatus() *status.Status { return e.st }
func (e *admissionClosedError) Unwrap() error              { return errUnavailable }

// IsAdmissionRejected reports whether err was already counted as an admission_closed rejection.
func IsAdmissionRejected(err error) bool {
	var target *admissionRejectedError
	return errors.As(err, &target)
}

// IsAdmissionClosed reports whether err came from a normal tunnel close (s.closed == true),
// which must NOT be counted as an admission rejection or business error.
func IsAdmissionClosed(err error) bool {
	var target *admissionClosedError
	return errors.As(err, &target)
}

func (g *Gate) HTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		if !g.enter() {
			g.recordReject(start)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		defer g.leave()
		next.ServeHTTP(w, r)
	})
}

// Unary runs outside the player filter, which can itself activate a worker.
func (g *Gate) Unary(next middleware.Handler) middleware.Handler {
	return func(ctx context.Context, req any) (any, error) {
		start := time.Now()
		if !g.enter() {
			g.recordReject(start)
			return nil, errRejected
		}
		defer g.leave()
		return next(ctx, req)
	}
}

func (g *Gate) Stream(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, next grpc.StreamHandler) error {
	switch info.FullMethod {
	case player.TunnelService_Tunnel_FullMethodName, room.TunnelService_Tunnel_FullMethodName:
		// Both handlers consume marked streams exclusively through ownership.TunnelProbe.
		if len(metadata.ValueFromIncomingContext(stream.Context(), "pantheon-probe")) != 0 {
			if err := next(srv, stream); err != nil {
				return err
			}
			// Sample after the challenge. Draining may have begun during the exchange.
			value := "closed"
			if snapshot := g.Status(); snapshot.State == "ready" {
				value = snapshot.ID
			}
			stream.SetTrailer(metadata.Pairs("pantheon-admission", value))
			return nil
		}
	default:
		return next(srv, stream)
	}
	start := time.Now()
	g.mu.Lock()
	g.updateLocked()
	if g.status.State != "ready" {
		g.mu.Unlock()
		g.recordReject(start)
		return errRejected
	}
	g.status.Connections++
	g.mu.Unlock()
	s := &tunnel{ServerStream: stream, gate: g}
	defer s.close()
	return next(srv, s)
}

// Both tunnels finish handling a frame (including its replies) before requesting
// the next one. A blocked Recv counts as a connection, never as admitted work.
type tunnel struct {
	grpc.ServerStream
	gate           *Gate
	active, closed bool // protected by gate.mu, including a late Player reader
}

func (s *tunnel) finishLocked() {
	if s.active {
		s.gate.status.Inflight--
		s.active = false
	}
}

func (s *tunnel) close() {
	g := s.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	s.closed = true
	s.finishLocked()
	g.status.Connections--
	g.updateLocked()
}

func (s *tunnel) RecvMsg(msg any) error {
	g := s.gate
	g.mu.Lock()
	s.finishLocked()
	closed := s.closed
	g.mu.Unlock()
	if closed {
		return errClosed
	}
	if err := s.ServerStream.RecvMsg(msg); err != nil {
		return err
	}
	start := time.Now()
	g.mu.Lock()
	g.updateLocked()
	if s.closed {
		g.mu.Unlock()
		return errClosed
	}
	if g.status.State != "ready" {
		g.mu.Unlock()
		g.recordReject(start)
		return errRejected
	}
	g.status.Inflight++
	s.active = true
	g.mu.Unlock()
	return nil
}
