// Package localstack orchestrates an isolated, loopback-only integration stack
// backed by the R86 startup topology contract and formal Roma packages.
package localstack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	pushv1 "github.com/go-pantheon/roma/gen/api/server/broadcaster/service/push/v1"
	gatev1 "github.com/go-pantheon/roma/gen/api/server/gate/service/push/v1"
	"github.com/go-pantheon/roma/pkg/downlink"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/timers"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// PushRecord captures an announcement received by a loopback gate listener.
type PushRecord struct {
	Gate  string
	Color string
	SID   int64
	Mod   int32
	Seq   int32
	Data  []byte
}

type loopbackGateServer struct {
	gatev1.UnimplementedPushServiceServer
	name     string
	color    string
	sid      int64
	mu       sync.Mutex
	received []PushRecord
	mode     atomic.Int32 // 0=queued, 1=partial
}

func (g *loopbackGateServer) Push(ctx context.Context, req *gatev1.PushRequest) (*gatev1.PushResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	colors := md.Get(downlink.HeaderColor)
	sids := md.Get(downlink.HeaderSID)
	if len(colors) != 1 || colors[0] != g.color || len(sids) != 1 || sids[0] != strconv.FormatInt(g.sid, 10) {
		_ = grpc.SetTrailer(ctx, metadata.Pairs(downlink.TrailerRejected, "1"))
		return nil, status.Error(codes.PermissionDenied, "domain mismatch")
	}
	body := req.GetBody()
	g.mu.Lock()
	g.received = append(g.received, PushRecord{
		Gate:  g.name,
		Color: colors[0],
		SID:   g.sid,
		Mod:   body.GetMod(),
		Seq:   body.GetSeq(),
		Data:  append([]byte(nil), body.GetData()...),
	})
	g.mu.Unlock()

	if g.mode.Load() == 1 {
		_ = grpc.SetTrailer(ctx, metadata.Pairs(
			downlink.TrailerQueued, "1",
			downlink.TrailerFailed, "1",
		))
		return &gatev1.PushResponse{Pushed: false}, nil
	}
	_ = grpc.SetTrailer(ctx, metadata.Pairs(
		downlink.TrailerQueued, "1",
		downlink.TrailerFailed, "0",
	))
	return &gatev1.PushResponse{Pushed: true}, nil
}

func (g *loopbackGateServer) records() []PushRecord {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]PushRecord, len(g.received))
	copy(out, g.received)
	return out
}

type localNode struct {
	retired atomic.Bool
}

func (n *localNode) Valid() bool                                 { return !n.retired.Load() }
func (n *localNode) Retire()                                     { n.retired.Store(true) }
func (*localNode) BootID() string                                { return "boot-localstack" }
func (n *localNode) Alive(context.Context, string) (bool, error) { return n.Valid(), nil }

type localState struct {
	mu     sync.Mutex
	events []string
}

type localPersister struct {
	id    int64
	epoch int64
	state *localState
}

func (p *localPersister) ID() int64 { return p.id }
func (p *localPersister) Token() ownership.Token {
	return ownership.Token{Epoch: p.epoch, BootID: "boot-localstack", ActivationID: "act-local"}
}
func (p *localPersister) Valid() bool                   { return true }
func (p *localPersister) UnsafeObject() any             { return p.state }
func (p *localPersister) Save(context.Context) error    { return nil }
func (p *localPersister) Release(context.Context) error { return nil }

type gateInstance struct {
	name string
	addr string
	ln   net.Listener
	srv  *grpc.Server
	impl *loopbackGateServer
}

// Stack holds a validated loopback integration stack.
type Stack struct {
	Topology   *startup.TopologySpec
	ReadyURL   string
	TimerStore *timers.MemoryStore
	TimerReg   *timers.Registry
	Runner     *timers.Runner
	Manager    *life.Manager

	node      *localNode
	stopMgr   func() error
	httpLn    net.Listener
	httpSrv   *http.Server
	gates     []*gateInstance
	statesMu  sync.Mutex
	states    map[int64]*localState
	ready     atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

// Start validates opts with startup.DefaultTopology and starts loopback gRPC
// gate listeners, a timer Runner backed by life.Manager, and an HTTP /readyz probe.
func Start(opts startup.TopologyOptions) (*Stack, error) {
	opts.BaseHost = "127.0.0.1"
	spec, err := startup.DefaultTopology(opts)
	if err != nil {
		return nil, err
	}
	if err := startup.ValidateTopology(spec); err != nil {
		return nil, err
	}

	s := &Stack{
		Topology: spec,
		node:     new(localNode),
		states:   make(map[int64]*localState),
	}

	scope := spec.Timers.Scope
	if scope == "" {
		scope, err = startup.SettlementScope(spec.Profile, spec.Color, startup.PrimaryDatabase)
		if err != nil {
			return nil, err
		}
	}
	s.TimerStore = timers.NewMemoryStore(scope, spec.SIDs[0])
	s.TimerReg = timers.NewRegistry()
	s.Manager, s.stopMgr = life.NewManager(
		slog.New(slog.DiscardHandler),
		s.node,
		life.NewContext,
		func(_ context.Context, id int64, _ bool) (life.Persistent, bool, error) {
			s.statesMu.Lock()
			defer s.statesMu.Unlock()
			st := s.states[id]
			if st == nil {
				st = &localState{}
				s.states[id] = st
			}
			return &localPersister{id: id, epoch: 1, state: st}, false, nil
		},
	)
	s.Runner = timers.NewRunner(
		s.TimerStore,
		s.Manager,
		s.node,
		s.TimerReg,
		timers.RunnerConfig{BatchSize: 8, LeaseDuration: 10 * time.Second},
		slog.New(slog.DiscardHandler),
	)

	for _, svc := range spec.Services {
		if svc.Role != "gate" {
			continue
		}
		var lc net.ListenConfig
		ln, err := lc.Listen(context.Background(), "tcp4", "127.0.0.1:0")
		if err != nil {
			_ = s.Shutdown(context.Background())
			return nil, err
		}
		srv := grpc.NewServer()
		impl := &loopbackGateServer{
			name:  svc.Name,
			color: spec.Color,
			sid:   svc.SID,
		}
		gatev1.RegisterPushServiceServer(srv, impl)
		go func() {
			_ = srv.Serve(ln)
		}()
		s.gates = append(s.gates, &gateInstance{
			name: svc.Name,
			addr: ln.Addr().String(),
			ln:   ln,
			srv:  srv,
			impl: impl,
		})
	}

	var httpLC net.ListenConfig
	httpLn, err := httpLC.Listen(context.Background(), "tcp4", "127.0.0.1:0")
	if err != nil {
		_ = s.Shutdown(context.Background())
		return nil, err
	}
	s.httpLn = httpLn
	mux := http.NewServeMux()
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !s.ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "ready",
			"schema": s.Topology.Schema,
			"mode":   s.Topology.Mode,
			"sids":   s.Topology.SIDs,
			"gates":  len(s.gates),
		})
	})
	s.httpSrv = &http.Server{Handler: mux, ReadHeaderTimeout: 3 * time.Second}
	go func() {
		_ = s.httpSrv.Serve(httpLn)
	}()
	s.ReadyURL = "http://" + httpLn.Addr().String() + "/readyz"
	s.ready.Store(true)
	return s, nil
}

// GateAddrs returns the live loopback IPv4:port addresses of all started gates.
func (s *Stack) GateAddrs() []string {
	out := make([]string, len(s.gates))
	for i, g := range s.gates {
		out[i] = g.addr
	}
	return out
}

// SetGatePartial toggles partial-failure response mode on gate index idx (for tests).
func (s *Stack) SetGatePartial(idx int, partial bool) {
	if idx < 0 || idx >= len(s.gates) {
		return
	}
	if partial {
		s.gates[idx].impl.mode.Store(1)
		return
	}
	s.gates[idx].impl.mode.Store(0)
}

// GateRecords returns a snapshot of announcements received by gate index idx.
func (s *Stack) GateRecords(idx int) []PushRecord {
	if idx < 0 || idx >= len(s.gates) {
		return nil
	}
	return s.gates[idx].impl.records()
}

// PlayerEvents returns recorded timer events for player uid.
func (s *Stack) PlayerEvents(uid int64) []string {
	s.statesMu.Lock()
	st := s.states[uid]
	s.statesMu.Unlock()
	if st == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]string, len(st.events))
	copy(out, st.events)
	return out
}

// PushAnnouncement broadcasts a validated announcement once to every loopback gate
// using formal downlink.DialGate and downlink.PushGate with no retry.
func (s *Stack) PushAnnouncement(ctx context.Context, color string, sid int64, data []byte) (downlink.Report, error) {
	body := &pushv1.PushBody{
		Mod:  downlink.AnnouncementMod,
		Seq:  downlink.AnnouncementSeq,
		Data: data,
	}
	validBody, err := downlink.ValidateAnnouncement(color, sid, []*pushv1.PushBody{body})
	if err != nil {
		return downlink.Report{}, err
	}
	results := make([]downlink.Status, len(s.gates))
	var wg sync.WaitGroup
	wg.Add(len(s.gates))
	for i, g := range s.gates {
		go func(idx int, addr string) {
			defer wg.Done()
			cc, dialErr := downlink.DialGate(addr)
			if dialErr != nil {
				results[idx] = downlink.StatusUnknown
				return
			}
			defer func() { _ = cc.Close() }()
			callCtx, cancel := context.WithTimeout(ctx, downlink.DefaultGateTimeout)
			defer cancel()
			results[idx] = downlink.PushGate(callCtx, cc, color, sid, validBody)
		}(i, g.addr)
	}
	wg.Wait()
	return downlink.Report{Results: results}, nil
}

// Shutdown cleanly stops HTTP, gRPC gate servers, and life.Manager.
func (s *Stack) Shutdown(ctx context.Context) error {
	s.closeOnce.Do(func() {
		s.ready.Store(false)
		var errs []error
		if s.httpSrv != nil {
			errs = append(errs, s.httpSrv.Shutdown(ctx))
		} else if s.httpLn != nil {
			errs = append(errs, s.httpLn.Close())
		}
		for _, g := range s.gates {
			if g.srv != nil {
				g.srv.Stop()
			}
			if g.ln != nil {
				_ = g.ln.Close()
			}
		}
		if s.stopMgr != nil {
			if err := s.stopMgr(); err != nil && !errors.Is(err, context.Canceled) {
				errs = append(errs, fmt.Errorf("stop life manager: %w", err))
			}
		}
		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}
