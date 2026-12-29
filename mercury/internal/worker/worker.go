package worker

import (
	"bytes"
	"compress/zlib"
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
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
	"github.com/pkg/errors"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

var _ core.Worker = (*Worker)(nil)

type Worker struct {
	xsync.Stoppable

	log *slog.Logger

	tcpCli   *tcp.Client
	adminCli *core.AdminClients
	dialog   xnet.ClientDialog

	taskChan chan task.Taskable
	partial  *clipkt.Packet // owned by the work loop

	userId     int64
	sid        int64
	hsInfo     *HandshakeInfo
	clientUser *climsg.UserProto
	session    xnet.Session

	startTime    time.Time
	workDuration time.Duration

	CompletedChan chan struct{}
	completed     atomic.Bool
	SentMsgCount  atomic.Uint32
	RecvMsgCount  atomic.Uint32
	PushMsgCount  atomic.Uint32
}

func NewWorker(userId int64, logger *slog.Logger) *Worker {
	w := &Worker{
		Stoppable:     xsync.NewStopper(time.Second * 10),
		log:           logger.With("module", fmt.Sprintf("worker-%d", userId)),
		userId:        userId,
		sid:           core.ServerId(),
		hsInfo:        &HandshakeInfo{},
		session:       xnet.DefaultSession(),
		taskChan:      make(chan task.Taskable),
		CompletedChan: make(chan struct{}),
	}

	return w
}

func (w *Worker) RunSession(ctx context.Context, jobs []*job.Job) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	w.hsInfo, err = newHandshakeInfo(w.userId)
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

func (w *Worker) exchange(ctx context.Context, t task.Taskable) error {
	if err := w.send(t); err != nil {
		return err
	}
	if w.partial != nil {
		return nil
	}
	for {
		done, err := w.receive(ctx, t)
		if err != nil || done {
			return err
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

func (w *Worker) send(t task.Taskable) (err error) {
	routeID, err := t.RouteID(w)
	if err != nil {
		return err
	}

	pkt := t.CSPacket()
	pkt.RouteId = routeID
	if !validNext(w.partial, pkt) {
		return errors.New("invalid fragment sequence")
	}
	pkt.Index = w.session.IncreaseCSIndex()

	in, err := proto.Marshal(pkt)
	if err != nil {
		err = errors.Wrapf(err, "Packet marshal failed. uid=%d mod=%d seq=%d", w.UID(), pkt.Mod, pkt.Seq)
		return
	}

	w.SentMsgCount.Add(1)
	task.LogCS(w.log, w.UID(), pkt)

	if err := w.dialog.Send(in); err != nil {
		return err
	}
	w.partial = nil
	if pkt.FragIndex+1 < pkt.FragCount {
		w.partial = pkt
	}
	return nil
}

func (w *Worker) receive(ctx context.Context, t task.Taskable) (done bool, err error) {
	var resp *clipkt.Packet

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	select {
	case <-w.StopTriggered():
		return false, xsync.ErrStopByTrigger
	case <-ctx.Done():
		return false, ctx.Err()
	case bytes, ok := <-w.dialog.Receive():
		if !ok {
			return false, errors.Errorf("tcp client disconnected")
		}

		if resp, err = w.decode(bytes); err != nil {
			return false, err
		}
	}

	isPush := codec.IsPushSC(climod.ModuleID(resp.Mod), resp.Seq)
	if isPush {
		w.PushMsgCount.Add(1)
	} else {
		w.RecvMsgCount.Add(1)
	}

	task.LogSC(w.log, w.UID(), resp)

	if isPush {
		return false, nil
	}

	return true, t.Receive(w, resp)
}

func (w *Worker) decode(pack []byte) (p *clipkt.Packet, err error) {
	p = &clipkt.Packet{}

	err = proto.Unmarshal(pack, p)
	if err != nil {
		return nil, errors.Wrapf(err, "Packet unmarshal failed. uid=%d mod=%d seq=%d", w.UID(), p.Mod, p.Seq)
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
		if err = w.tcpCli.Stop(ctx); err != nil {
			return err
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
