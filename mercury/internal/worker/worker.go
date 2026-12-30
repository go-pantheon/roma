package worker

import (
	"bytes"
	"compress/zlib"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-pantheon/fabrica-net/client"
	tcp "github.com/go-pantheon/fabrica-net/tcp/client"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/xsync"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	climod "github.com/go-pantheon/roma/gen/api/client/module"
	clipkt "github.com/go-pantheon/roma/gen/api/client/packet"
	"github.com/go-pantheon/roma/gen/app/codec"
	"github.com/go-pantheon/roma/mercury/internal/core"
	"github.com/go-pantheon/roma/mercury/internal/job"
	"github.com/go-pantheon/roma/mercury/internal/job/system"
	"github.com/go-pantheon/roma/mercury/internal/task"
	"github.com/go-pantheon/roma/pkg/clientwire"
	"github.com/pkg/errors"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	defaultExchangeTimeout = 10 * time.Second
	// DefaultNoticeLimit bounds the in-memory recent notice history per Worker.
	DefaultNoticeLimit = 64
)

// Notice is one validated mod=7 public announcement received by a Worker.
type Notice struct {
	Mod  climod.ModuleID
	Seq  int32
	Text string
	Raw  []byte
}

// DialogOption configures a Worker created with injected session and dialog.
type DialogOption func(*Worker)

// WithNoticeHandler registers an ordered callback for validated mod=7 notices.
func WithNoticeHandler(fn func(Notice)) DialogOption {
	return func(w *Worker) {
		w.onNotice = fn
	}
}

// WithPushHandler registers an ordered callback for legacy mod 1..6 pushes.
func WithPushHandler(fn func(*clipkt.Packet)) DialogOption {
	return func(w *Worker) {
		w.onPush = fn
	}
}

// WithExchangeTimeout overrides the overall per-exchange wait deadline.
func WithExchangeTimeout(d time.Duration) DialogOption {
	return func(w *Worker) {
		if d > 0 {
			w.exchangeTimeout = d
		}
	}
}

// WithNoticeLimit bounds how many most recent notices are retained in memory.
func WithNoticeLimit(limit int) DialogOption {
	return func(w *Worker) {
		if limit > 0 {
			w.noticeLimit = limit
		}
	}
}

var _ core.Worker = (*Worker)(nil)

type Worker struct {
	xsync.Stoppable

	log *slog.Logger

	tcpCli   *tcp.Client
	adminCli *core.AdminClients
	dialog   xnet.ClientDialog

	taskChan          chan task.Taskable
	partial           *clipkt.Packet // owned by the work loop
	partialFirstIndex int32          // first fragment index for reply correlation

	userId          int64
	sid             int64
	hsInfo          *HandshakeInfo
	clientUser      *climsg.UserProto
	session         xnet.Session
	exchangeTimeout time.Duration

	noticeMu    sync.Mutex
	notices     []Notice
	noticeLimit int
	onNotice    func(Notice)
	onPush      func(*clipkt.Packet)

	startTime    time.Time
	workDuration time.Duration

	desyncErr atomic.Pointer[desyncError]

	CompletedChan chan struct{}
	completed     atomic.Bool
	SentMsgCount  atomic.Uint32
	RecvMsgCount  atomic.Uint32
	PushMsgCount  atomic.Uint32
	NoticeCount   atomic.Uint32
}

func NewWorker(userId int64, logger *slog.Logger) *Worker {
	rawSID := core.ServerId()
	sid, err := normalizeServerID(rawSID)
	if err != nil {
		sid = rawSID
	}

	w := &Worker{
		Stoppable:       xsync.NewStopper(time.Second * 10),
		log:             logger.With("module", fmt.Sprintf("worker-%d", userId)),
		userId:          userId,
		sid:             sid,
		hsInfo:          &HandshakeInfo{},
		session:         xnet.DefaultSession(),
		exchangeTimeout: defaultExchangeTimeout,
		noticeLimit:     DefaultNoticeLimit,
		taskChan:        make(chan task.Taskable),
		CompletedChan:   make(chan struct{}),
	}

	return w
}

// NewDialogWorker constructs a formal Worker with an injected session and
// ClientDialog without reading Mercury global configuration.
func NewDialogWorker(userID int64, logger *slog.Logger, session xnet.Session, dialog xnet.ClientDialog, opts ...DialogOption) (*Worker, error) {
	if userID <= 0 {
		return nil, errors.Errorf("positive user ID required, got %d", userID)
	}
	if dialog == nil {
		return nil, errors.New("client dialog is required")
	}
	if logger == nil {
		logger = slog.Default()
	}
	if session == nil {
		session = xnet.DefaultSession()
	}
	w := &Worker{
		Stoppable:       xsync.NewStopper(defaultExchangeTimeout),
		log:             logger.With("module", fmt.Sprintf("worker-%d", userID)),
		userId:          userID,
		hsInfo:          &HandshakeInfo{},
		session:         session,
		dialog:          dialog,
		exchangeTimeout: defaultExchangeTimeout,
		noticeLimit:     DefaultNoticeLimit,
		taskChan:        make(chan task.Taskable),
		CompletedChan:   make(chan struct{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(w)
		}
	}
	return w, nil
}

func (w *Worker) RunSession(ctx context.Context, jobs []*job.Job) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	sid, err := w.resolvedSID()
	if err != nil {
		return err
	}
	w.sid = sid
	w.hsInfo, err = newHandshakeInfo(w.userId, sid)
	if err != nil {
		return err
	}

	addrs := core.BootConf().Gate.Addr
	addr := addrs[w.userId%int64(len(addrs))]

	w.tcpCli = tcp.NewClient(w.userId, addr, func(id uint64) (xnet.Pack, error) {
		return w.handshakePack(ctx, w.hsInfo.token, w.hsInfo.cliPub[:])
	}, client.WithAuthFunc(w.Auth))

	// The TCP dialer sets the connection deadline when this context ends.
	session, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer stop()
		stopErr := w.Stop(cleanup)
		if err == nil {
			err = ctx.Err()
		}
		if err == nil {
			err = stopErr
		}
	}()

	w.startTime = time.Now()
	if err := w.tcpCli.Start(session); err != nil {
		return err
	}

	dialog, ok := w.tcpCli.DefaultDialog()
	if !ok {
		return errors.New("tcp client disconnected")
	}

	w.dialog = dialog

	w.log.InfoContext(ctx, "connect to gate", "uid", w.UID(), "bind", w.tcpCli.Bind())
	return w.Run(session, jobs)
}

func (w *Worker) Run(ctx context.Context, jobs []*job.Job) error {
	eg, workCtx := errgroup.WithContext(ctx)
	eg.Go(func() error {
		return w.assign(workCtx, jobs)
	})
	eg.Go(func() error {
		heartbeat := time.NewTicker(core.AppConf().HeartbeatInterval.AsDuration())
		defer heartbeat.Stop()
		return w.work(workCtx, heartbeat.C)
	})

	if err := eg.Wait(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	w.complete()
	return nil
}

func (w *Worker) assign(ctx context.Context, jobs []*job.Job) error {
	dealTicker := time.NewTicker(core.AppConf().WorkMinInterval.AsDuration())
	defer dealTicker.Stop()

	defer close(w.taskChan)

	for _, j := range jobs {
		for _, t := range j.Tasks {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-dealTicker.C:
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case w.taskChan <- t:
			}
		}
	}
	return nil
}

// A heartbeat is an independent request. Schedule it only between complete
// messages, never instead of a queued task or between two fragments.
func (w *Worker) work(ctx context.Context, heartbeat <-chan time.Time) error {
	return xsync.Run(func() error {
		for {
			tick := heartbeat
			if w.partial != nil {
				tick = nil
			}
			var t task.Taskable
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-w.StopTriggered():
				return xsync.ErrStopByTrigger
			case <-tick:
				t = system.NewHeartbeatTask()
			case next, ok := <-w.taskChan:
				if !ok {
					if err := ctx.Err(); err != nil {
						return err
					}
					if w.partial != nil {
						return errors.New("incomplete fragment sequence")
					}
					return nil
				}
				t = next
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := w.exchange(ctx, t); err != nil {
				return err
			}
		}
	})
}

func (w *Worker) isStopped() bool {
	if w.Stoppable == nil {
		return false
	}
	select {
	case <-w.StopTriggered():
		return true
	default:
		return false
	}
}

func (w *Worker) desyncedErr() error {
	if err := w.desyncErr.Load(); err != nil {
		return err
	}
	return nil
}

func (w *Worker) markDesynced(cause error) error {
	if cause == nil {
		cause = errors.New("protocol stream desynced")
	}
	var already *desyncError
	if errors.As(cause, &already) {
		w.desyncErr.CompareAndSwap(nil, already)
		return w.desyncErr.Load()
	}
	next := &desyncError{cause: cause}
	if w.desyncErr.CompareAndSwap(nil, next) {
		return next
	}
	return w.desyncErr.Load()
}

func (w *Worker) checkWaitActive(ctx context.Context) error {
	if w.isStopped() {
		return xsync.ErrStopByTrigger
	}
	if ctx != nil {
		return ctx.Err()
	}
	return nil
}

// Exchange executes one formal request/response exchange on this Worker,
// delivering interleaved announcements and legacy pushes without resetting the
// overall wait deadline.
func (w *Worker) Exchange(ctx context.Context, t task.Taskable) error {
	if err := w.desyncedErr(); err != nil {
		return err
	}
	if t == nil {
		return errors.New("task is nil")
	}
	if w.dialog == nil {
		return errors.New("client dialog is nil")
	}
	if err := w.checkWaitActive(ctx); err != nil {
		return err
	}
	return w.exchange(ctx, t)
}

func (w *Worker) nextPacket(ctx context.Context) (*clipkt.Packet, bool, error) {
	if err := w.checkWaitActive(ctx); err != nil {
		return nil, false, err
	}
	select {
	case <-w.StopTriggered():
		return nil, false, xsync.ErrStopByTrigger
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case raw, ok := <-w.dialog.Receive():
		if !ok {
			return nil, true, errors.Errorf("tcp client disconnected")
		}
		pkt, err := w.decode(raw)
		if err != nil {
			return nil, true, err
		}
		return pkt, false, nil
	}
}

// ReceiveNotice explicitly waits for one validated mod=7 announcement while
// idle (without sending a request), reusing decode validation and one overall
// wait deadline while preserving interleaved legacy 1..6 pushes.
func (w *Worker) ReceiveNotice(ctx context.Context) (Notice, error) {
	if err := w.desyncedErr(); err != nil {
		return Notice{}, err
	}
	if w.dialog == nil {
		return Notice{}, errors.New("client dialog is nil")
	}
	if err := w.checkWaitActive(ctx); err != nil {
		return Notice{}, err
	}
	waitCtx, cancel := context.WithTimeout(ctx, w.exchangeWaitTimeout())
	defer cancel()
	for {
		resp, streamErr, err := w.nextPacket(waitCtx)
		if err != nil {
			if streamErr {
				return Notice{}, w.markDesynced(err)
			}
			return Notice{}, err
		}
		if climod.ModuleID(resp.Mod) == climod.ModuleID_Announcement {
			w.PushMsgCount.Add(1)
			w.NoticeCount.Add(1)
			task.LogSC(w.log, w.UID(), resp)
			notice := w.deliverNotice(resp)
			if err := w.checkWaitActive(waitCtx); err != nil {
				return Notice{}, err
			}
			return notice, nil
		}
		if codec.IsPushSC(climod.ModuleID(resp.Mod), resp.Seq) {
			w.PushMsgCount.Add(1)
			task.LogSC(w.log, w.UID(), resp)
			if w.onPush != nil {
				w.onPush(proto.CloneOf(resp))
			}
			if err := w.checkWaitActive(waitCtx); err != nil {
				return Notice{}, err
			}
			continue
		}
		return Notice{}, w.markDesynced(errors.Errorf("unexpected non-notice packet while idle: mod=%d seq=%d", resp.Mod, resp.Seq))
	}
}

// Notices returns a snapshot copy of the bounded most recent validated mod=7
// announcements in strict arrival order.
func (w *Worker) Notices() []Notice {
	w.noticeMu.Lock()
	defer w.noticeMu.Unlock()
	out := make([]Notice, len(w.notices))
	for i, n := range w.notices {
		n.Raw = bytes.Clone(n.Raw)
		out[i] = n
	}
	return out
}

type authContextWaiter interface {
	WaitAuthedContext(ctx context.Context) error
}

func (w *Worker) exchangeWaitTimeout() time.Duration {
	if w.exchangeTimeout > 0 {
		return w.exchangeTimeout
	}
	return defaultExchangeTimeout
}

func (w *Worker) waitAuthed(ctx context.Context) error {
	if w.dialog == nil {
		return nil
	}
	waiter, ok := w.dialog.(authContextWaiter)
	if !ok {
		return nil
	}
	if err := w.checkWaitActive(ctx); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	waitCtx, cancelWait := context.WithTimeout(ctx, w.exchangeWaitTimeout())
	defer cancelWait()

	authCtx, cancelAuth := context.WithCancelCause(waitCtx)
	defer cancelAuth(nil)

	if w.Stoppable != nil {
		stopCh := w.StopTriggered()
		select {
		case <-stopCh:
			return xsync.ErrStopByTrigger
		default:
		}
		stopDone := make(chan struct{})
		go func() {
			defer close(stopDone)
			select {
			case <-stopCh:
				cancelAuth(xsync.ErrStopByTrigger)
			case <-authCtx.Done():
			}
		}()
		defer func() {
			cancelAuth(nil)
			<-stopDone
		}()
	}

	if err := waiter.WaitAuthedContext(authCtx); err != nil {
		if errors.Is(err, context.Canceled) && (errors.Is(context.Cause(authCtx), xsync.ErrStopByTrigger) || (w.isStopped() && waitCtx.Err() == nil)) {
			return xsync.ErrStopByTrigger
		}
		return err
	}
	return w.checkWaitActive(waitCtx)
}

func (w *Worker) exchange(ctx context.Context, t task.Taskable) error {
	if ctx == nil {
		ctx = context.Background()
	}
	waitCtx, cancel := context.WithTimeout(ctx, w.exchangeWaitTimeout())
	defer cancel()

	req, err := w.sendContext(waitCtx, t)
	if err != nil {
		return err
	}
	if w.partial != nil {
		return nil
	}
	for {
		done, err := w.receive(waitCtx, t, req)
		if err != nil {
			return w.markDesynced(err)
		}
		if done {
			return nil
		}
	}
}

func validNext(prev, p *clipkt.Packet) bool {
	if p.FragId == 0 {
		return prev == nil && p.FragIndex == 0 && p.FragCount == 0
	}
	if p.FragCount < 2 || p.FragCount > 256 || p.FragIndex < 0 || p.FragIndex >= p.FragCount || len(p.Data) == 0 {
		return false
	}
	if prev == nil {
		return p.FragIndex == 0
	}
	return p.FragIndex == prev.FragIndex+1 && p.FragId == prev.FragId && p.FragCount == prev.FragCount &&
		p.Mod == prev.Mod && p.Seq == prev.Seq && p.RouteId == prev.RouteId && p.ConnId == prev.ConnId && p.DataVersion == prev.DataVersion
}

func (w *Worker) send(t task.Taskable) (*clipkt.Packet, error) {
	return w.sendContext(context.Background(), t)
}

func (w *Worker) sendContext(ctx context.Context, t task.Taskable) (*clipkt.Packet, error) {
	if err := w.desyncedErr(); err != nil {
		return nil, err
	}
	if err := w.checkWaitActive(ctx); err != nil {
		return nil, err
	}
	if w.dialog == nil {
		return nil, errors.New("client dialog is nil")
	}
	routeID, err := t.RouteID(w)
	if err != nil {
		return nil, err
	}

	pkt := t.CSPacket()
	if pkt == nil {
		return nil, errors.New("outbound packet is nil")
	}
	pkt.RouteId = routeID
	if err := validateOutboundPacket(pkt); err != nil {
		return nil, err
	}
	if !validNext(w.partial, pkt) {
		return nil, errors.New("invalid fragment sequence")
	}
	if err := w.waitAuthed(ctx); err != nil {
		return nil, err
	}
	if err := w.checkWaitActive(ctx); err != nil {
		return nil, err
	}
	cur := w.session.CSIndex()
	if cur < 0 || cur == math.MaxInt32 {
		return nil, errors.Errorf("packet index out of positive range: current=%d", cur)
	}
	nextIndex := cur + 1
	pkt.Index = nextIndex

	in, err := proto.Marshal(pkt)
	if err != nil {
		return nil, errors.Wrapf(err, "Packet marshal failed. uid=%d mod=%d seq=%d", w.UID(), pkt.Mod, pkt.Seq)
	}
	if err := w.checkWaitActive(ctx); err != nil {
		return nil, err
	}

	task.LogCS(w.log, w.UID(), pkt)
	if err := w.checkWaitActive(ctx); err != nil {
		return nil, err
	}

	if got := w.session.IncreaseCSIndex(); got != nextIndex {
		return nil, w.markDesynced(errors.Errorf("packet index mismatch: got %d want %d", got, nextIndex))
	}

	w.SentMsgCount.Add(1)
	if err := w.dialog.Send(in); err != nil {
		return nil, w.markDesynced(err)
	}
	corr := proto.CloneOf(pkt)
	if pkt.FragId != 0 && pkt.FragIndex == 0 {
		w.partialFirstIndex = pkt.Index
	}
	w.partial = nil
	if pkt.FragIndex+1 < pkt.FragCount {
		w.partial = pkt
	} else if pkt.FragId != 0 {
		corr.Index = w.partialFirstIndex
		w.partialFirstIndex = 0
	}
	return corr, nil
}

func validateOutboundPacket(p *clipkt.Packet) error {
	if p == nil {
		return errors.New("outbound packet is nil")
	}
	switch climod.ModuleID(p.Mod) {
	case climod.ModuleID_Announcement:
		return errors.New("announcement module is downlink-only")
	case climod.ModuleID_Guild:
		if p.RouteId <= 0 {
			return errors.Errorf("guild packet requires positive route_id, got %d", p.RouteId)
		}
		if p.Obj != 0 {
			return errors.Errorf("guild request obj must be zero, got %d", p.Obj)
		}
		if err := clientwire.ValidateGuildPacketHeader(p); err != nil {
			return err
		}
		if _, ok := clientwire.DecodeGuildRequest(p.Seq, p.Data); !ok {
			return errors.Errorf("invalid guild request payload for seq=%d", p.Seq)
		}
	}
	return nil
}

func (w *Worker) receive(ctx context.Context, t task.Taskable, req *clipkt.Packet) (done bool, err error) {
	resp, _, err := w.nextPacket(ctx)
	if err != nil {
		return false, err
	}

	if climod.ModuleID(resp.Mod) == climod.ModuleID_Announcement {
		w.PushMsgCount.Add(1)
		w.NoticeCount.Add(1)
		task.LogSC(w.log, w.UID(), resp)
		w.deliverNotice(resp)
		if err := w.checkWaitActive(ctx); err != nil {
			return false, err
		}
		return false, nil
	}

	isPush := codec.IsPushSC(climod.ModuleID(resp.Mod), resp.Seq)
	if isPush {
		w.PushMsgCount.Add(1)
		task.LogSC(w.log, w.UID(), resp)
		if w.onPush != nil {
			w.onPush(proto.CloneOf(resp))
		}
		if err := w.checkWaitActive(ctx); err != nil {
			return false, err
		}
		return false, nil
	}

	w.RecvMsgCount.Add(1)
	task.LogSC(w.log, w.UID(), resp)
	if err := validateResponseCorrelation(req, resp); err != nil {
		return false, err
	}
	if err := w.checkWaitActive(ctx); err != nil {
		return false, err
	}

	return true, t.Receive(w, resp)
}

func (w *Worker) deliverNotice(resp *clipkt.Packet) Notice {
	n := Notice{
		Mod:  climod.ModuleID(resp.Mod),
		Seq:  resp.Seq,
		Text: string(resp.Data),
		Raw:  bytes.Clone(resp.Data),
	}
	limit := w.noticeLimit
	if limit <= 0 {
		limit = DefaultNoticeLimit
	}
	w.noticeMu.Lock()
	w.notices = append(w.notices, n)
	if len(w.notices) > limit {
		excess := len(w.notices) - limit
		copy(w.notices, w.notices[excess:])
		clear(w.notices[limit:])
		w.notices = w.notices[:limit]
	}
	w.noticeMu.Unlock()
	out := Notice{
		Mod:  n.Mod,
		Seq:  n.Seq,
		Text: n.Text,
		Raw:  bytes.Clone(n.Raw),
	}
	if w.onNotice != nil {
		w.onNotice(Notice{
			Mod:  out.Mod,
			Seq:  out.Seq,
			Text: out.Text,
			Raw:  bytes.Clone(out.Raw),
		})
	}
	return out
}

func validateResponseCorrelation(req, resp *clipkt.Packet) error {
	if req == nil || resp == nil {
		return errors.New("missing request or response packet")
	}
	if resp.Mod != req.Mod || resp.Seq != req.Seq {
		return errors.Errorf("response mod/seq mismatch: got <%d-%d> want <%d-%d>", resp.Mod, resp.Seq, req.Mod, req.Seq)
	}
	if climod.ModuleID(req.Mod) == climod.ModuleID_Guild {
		if resp.Index != req.Index || resp.Index <= 0 {
			return errors.Errorf("guild response index mismatch: got %d want %d", resp.Index, req.Index)
		}
		if resp.ConnId != req.ConnId {
			return errors.Errorf("guild response conn_id mismatch: got %d want %d", resp.ConnId, req.ConnId)
		}
		if resp.RouteId != req.RouteId || resp.Obj != req.RouteId {
			return errors.Errorf("guild response route/obj mismatch: route=%d obj=%d want=%d", resp.RouteId, resp.Obj, req.RouteId)
		}
		return nil
	}
	if resp.Index != 0 && resp.Index != req.Index {
		return errors.Errorf("response index mismatch: got %d want %d", resp.Index, req.Index)
	}
	if resp.ConnId != 0 && resp.ConnId != req.ConnId {
		return errors.Errorf("response conn_id mismatch: got %d want %d", resp.ConnId, req.ConnId)
	}
	if resp.RouteId != 0 && req.RouteId != 0 && resp.RouteId != req.RouteId {
		return errors.Errorf("response route mismatch: got %d want %d", resp.RouteId, req.RouteId)
	}
	return nil
}

func (w *Worker) decode(pack []byte) (p *clipkt.Packet, err error) {
	p = &clipkt.Packet{}

	err = proto.Unmarshal(pack, p)
	if err != nil {
		return nil, errors.Wrapf(err, "Packet unmarshal failed. uid=%d mod=%d seq=%d", w.UID(), p.Mod, p.Seq)
	}

	switch climod.ModuleID(p.Mod) {
	case climod.ModuleID_Announcement:
		if _, err := clientwire.ValidateAnnouncementPacket(p); err != nil {
			return nil, errors.Wrapf(err, "invalid announcement packet. uid=%d", w.UID())
		}
		return p, nil
	case climod.ModuleID_Guild:
		if err := clientwire.ValidateGuildPacketHeader(p); err != nil {
			return nil, errors.Wrapf(err, "invalid guild packet. uid=%d", w.UID())
		}
		return p, nil
	}

	if p.Compress {
		p.Data, err = decompressPacket(p.Data)
		if err != nil {
			return nil, errors.Wrapf(err, "Packet decompress failed. uid=%d mod=%d seq=%d", w.UID(), p.Mod, p.Seq)
		}
		p.Compress = false
	}
	return p, nil
}

func decompressPacket(data []byte) ([]byte, error) {
	const maxResponseBytes = 4 << 20
	reader, err := zlib.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	body, readErr := io.ReadAll(io.LimitReader(reader, maxResponseBytes+1))
	closeErr := reader.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if len(body) > maxResponseBytes {
		return nil, errors.New("decompressed packet too large")
	}
	return body, nil
}

func (w *Worker) Stop(ctx context.Context) error {
	return w.TurnOff(func() (err error) {
		if w.tcpCli != nil {
			if err = w.tcpCli.Stop(ctx); err != nil {
				return err
			}
		}

		w.workDuration = time.Since(w.startTime)

		w.log.InfoContext(ctx, "worker closed", "uid", w.UID())
		w.log.InfoContext(ctx, w.Output())

		return nil
	})
}

func (w *Worker) SetClientUser(p *climsg.UserProto) {
	w.clientUser = p
	w.log.Info("set client user", "uid", w.UID(), "user", protojson.Format(p))
}

func (w *Worker) GetClientUser() (*climsg.UserProto, error) {
	if w.clientUser == nil {
		return nil, errors.Errorf("clientUser is nil. uid=%d", w.UID())
	}

	return w.clientUser, nil
}

func (w *Worker) Output() string {
	var s strings.Builder

	fmt.Fprintf(&s, "[worker-%d] ", w.UID())

	if w.completed.Load() {
		s.WriteString("completed.")
	} else {
		s.WriteString("not completed.")
	}

	fmt.Fprintf(&s, " spent: %.4fs", w.workDuration.Seconds())
	fmt.Fprintf(&s, " sent: %d", w.SentMsgCount.Load())
	fmt.Fprintf(&s, " recv: %d", w.RecvMsgCount.Load())
	fmt.Fprintf(&s, " push: %d", w.PushMsgCount.Load())

	return s.String()
}

func (w *Worker) complete() {
	w.completed.Store(true)
}

func (w *Worker) Log() *slog.Logger {
	return w.log
}

func (w *Worker) UID() int64 {
	return w.userId
}

func (w *Worker) AdminClient() *core.AdminClients {
	return w.adminCli
}
