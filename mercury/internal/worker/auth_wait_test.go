package worker

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/xsync"
	clipkt "github.com/go-pantheon/roma/gen/api/client/packet"
	guildtask "github.com/go-pantheon/roma/mercury/internal/task/guild"
	"github.com/go-pantheon/roma/pkg/clientwire"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

var errTestDialogUnauthed = errors.New("dialog not authenticated")

// controllableAuthDialog implements xnet.ClientDialog plus optional
// WaitAuthedContext(ctx) error, rejecting Send until auth succeeds.
type controllableAuthDialog struct {
	authCh       chan struct{}
	authOnce     sync.Once
	mu           sync.Mutex
	authed       bool
	authErr      error
	sent         []*clipkt.Packet
	recv         chan xnet.Pack
	onSend       func(req *clipkt.Packet, recv chan<- xnet.Pack) error
	onWaitEnter  func(ctx context.Context)
	onWaitReturn func(ctx context.Context) (override bool, err error)

	waitCalls       atomic.Int32
	legacyWaitCalls atomic.Int32
}

func newControllableAuthDialog(buf int, onSend func(req *clipkt.Packet, recv chan<- xnet.Pack) error) *controllableAuthDialog {
	return &controllableAuthDialog{
		authCh: make(chan struct{}),
		recv:   make(chan xnet.Pack, buf),
		onSend: onSend,
	}
}

func (d *controllableAuthDialog) ID() uint64 { return 1 }

func (d *controllableAuthDialog) WaitAuthed() {
	d.legacyWaitCalls.Add(1)
	panic("formal Worker must not call unbounded WaitAuthed when WaitAuthedContext is supported")
}

func (d *controllableAuthDialog) WaitAuthedContext(ctx context.Context) error {
	d.waitCalls.Add(1)
	if d.onWaitEnter != nil {
		d.onWaitEnter(ctx)
	}
	if d.onWaitReturn != nil {
		if override, err := d.onWaitReturn(ctx); override {
			return err
		}
	}
	select {
	case <-d.authCh:
		d.mu.Lock()
		err := d.authErr
		d.mu.Unlock()
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *controllableAuthDialog) completeAuth(err error) {
	d.authOnce.Do(func() {
		d.mu.Lock()
		d.authErr = err
		d.authed = err == nil
		d.mu.Unlock()
		close(d.authCh)
	})
}

func (d *controllableAuthDialog) Send(raw xnet.Pack) error {
	d.mu.Lock()
	if !d.authed {
		err := d.authErr
		if err == nil {
			err = errTestDialogUnauthed
		}
		d.mu.Unlock()
		return err
	}
	p := new(clipkt.Packet)
	if err := proto.Unmarshal(raw, p); err != nil {
		d.mu.Unlock()
		return err
	}
	d.sent = append(d.sent, p)
	onSend := d.onSend
	d.mu.Unlock()
	if onSend != nil {
		return onSend(p, d.recv)
	}
	return nil
}

func (d *controllableAuthDialog) Receive() <-chan xnet.Pack {
	return d.recv
}

func (d *controllableAuthDialog) sentPackets() []*clipkt.Packet {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*clipkt.Packet, len(d.sent))
	copy(out, d.sent)
	return out
}

func guildOKOnSend(t *testing.T, ver int64) func(req *clipkt.Packet, recv chan<- xnet.Pack) error {
	t.Helper()
	return func(req *clipkt.Packet, recv chan<- xnet.Pack) error {
		recv <- mustMarshalPacket(t, &clipkt.Packet{
			Mod:     req.Mod,
			Seq:     req.Seq,
			Index:   req.Index,
			RouteId: req.RouteId,
			Obj:     req.RouteId,
			Data:    encodeGuildOK(ver, clientwire.GuildRoleLeader, []clientwire.GuildParticipant{{UID: 17, SID: 1}}, nil),
		})
		return nil
	}
}

func TestWorkerWaitAuthedLateHandshakeCancelZeroEffectsAndReusable(t *testing.T) {
	t.Parallel()

	t.Run("cancel_before_late_handshake_does_not_send_and_next_request_succeeds", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			entered := make(chan struct{}, 1)
			dlg := newControllableAuthDialog(4, guildOKOnSend(t, 1))
			dlg.onWaitEnter = func(context.Context) {
				select {
				case entered <- struct{}{}:
				default:
				}
			}

			w, err := NewDialogWorker(17, slog.New(slog.DiscardHandler), xnet.DefaultSession(), dlg,
				WithExchangeTimeout(time.Second),
			)
			require.NoError(t, err)

			// Caller invokes Exchange directly without WaitAuthed or host timer.
			ctx1, cancel1 := context.WithCancel(t.Context())
			done1 := make(chan error, 1)
			go func() {
				done1 <- w.Exchange(ctx1, guildtask.NewCreateTask(72, nil))
			}()

			<-entered
			synctest.Wait()
			require.Empty(t, dlg.sentPackets())
			require.Zero(t, w.SentMsgCount.Load())
			require.Zero(t, w.session.CSIndex())

			// Cancel request 1 before auth completes.
			cancel1()
			err = <-done1
			require.ErrorIs(t, err, context.Canceled)
			require.NotErrorIs(t, err, ErrDesynced)
			require.Empty(t, dlg.sentPackets())
			require.Zero(t, w.SentMsgCount.Load())
			require.Zero(t, w.session.CSIndex())
			require.Zero(t, dlg.legacyWaitCalls.Load())

			// Late handshake completes after cancellation: canceled request must never be sent.
			dlg.completeAuth(nil)
			synctest.Wait()
			require.Empty(t, dlg.sentPackets())
			require.Zero(t, w.SentMsgCount.Load())
			require.Zero(t, w.session.CSIndex())

			// Subsequent valid request completes normally starting at index 1.
			gt2 := guildtask.NewCreateTask(72, nil)
			require.NoError(t, w.Exchange(t.Context(), gt2))
			reply, ok := gt2.Reply()
			require.True(t, ok)
			require.Equal(t, clientwire.GuildCodeOK, reply.Code)
			require.EqualValues(t, 1, reply.Version)
			sent := dlg.sentPackets()
			require.Len(t, sent, 1)
			require.EqualValues(t, 1, sent[0].Index)
			require.EqualValues(t, 1, w.session.CSIndex())
			require.Equal(t, uint32(1), w.SentMsgCount.Load())
			require.Equal(t, uint32(1), w.RecvMsgCount.Load())
			require.Zero(t, dlg.legacyWaitCalls.Load())
		})
	})

	t.Run("racing_nil_from_wait_authed_after_cancel_still_aborts_before_send", func(t *testing.T) {
		t.Parallel()

		const startIndex int32 = 41
		ss := xnet.NewSession(17, "blue", 0, xnet.WithCSIndex(startIndex))
		ctx1, cancel1 := context.WithCancel(t.Context())
		var firstCall atomic.Bool
		dlg := newControllableAuthDialog(4, guildOKOnSend(t, 2))
		dlg.onWaitReturn = func(context.Context) (bool, error) {
			if firstCall.CompareAndSwap(false, true) {
				// Simulate handshake finishing right as caller ctx cancels.
				dlg.completeAuth(nil)
				cancel1()
				return true, nil
			}
			return false, nil
		}

		w, err := NewDialogWorker(17, slog.New(slog.DiscardHandler), ss, dlg,
			WithExchangeTimeout(time.Second),
		)
		require.NoError(t, err)

		err = w.Exchange(ctx1, guildtask.NewCreateTask(72, nil))
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, ErrDesynced)
		require.Empty(t, dlg.sentPackets())
		require.Zero(t, w.SentMsgCount.Load())
		require.Equal(t, startIndex, ss.CSIndex())

		// Next valid request sends with continuous index startIndex+1.
		gt2 := guildtask.NewCreateTask(72, nil)
		require.NoError(t, w.Exchange(t.Context(), gt2))
		reply, ok := gt2.Reply()
		require.True(t, ok)
		require.Equal(t, clientwire.GuildCodeOK, reply.Code)
		sent := dlg.sentPackets()
		require.Len(t, sent, 1)
		require.Equal(t, startIndex+1, sent[0].Index)
		require.Equal(t, startIndex+1, ss.CSIndex())
		require.Equal(t, uint32(1), w.SentMsgCount.Load())
	})
}

func TestWorkerWaitAuthedStopWakeupAndRejection(t *testing.T) {
	t.Parallel()

	t.Run("stop_wakes_blocked_wait_authed_immediately", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			entered := make(chan struct{}, 1)
			dlg := newControllableAuthDialog(4, guildOKOnSend(t, 1))
			dlg.onWaitEnter = func(context.Context) {
				select {
				case entered <- struct{}{}:
				default:
				}
			}

			w, err := NewDialogWorker(17, slog.New(slog.DiscardHandler), xnet.DefaultSession(), dlg,
				WithExchangeTimeout(10*time.Second),
			)
			require.NoError(t, err)

			start := time.Now()
			done := make(chan error, 1)
			go func() {
				done <- w.Exchange(t.Context(), guildtask.NewCreateTask(72, nil))
			}()

			<-entered
			synctest.Wait()
			require.NoError(t, w.Stop(context.Background()))

			err = <-done
			require.ErrorIs(t, err, xsync.ErrStopByTrigger)
			require.NotErrorIs(t, err, ErrDesynced)
			require.Equal(t, start, time.Now())
			require.Empty(t, dlg.sentPackets())
			require.Zero(t, w.SentMsgCount.Load())
			require.Zero(t, w.session.CSIndex())

			// Late handshake after Stop still produces zero sends.
			dlg.completeAuth(nil)
			synctest.Wait()
			require.Empty(t, dlg.sentPackets())
			require.Zero(t, w.SentMsgCount.Load())
			require.Zero(t, w.session.CSIndex())
		})
	})

	t.Run("racing_nil_from_wait_authed_after_stop_aborts_before_send", func(t *testing.T) {
		t.Parallel()

		var w *Worker
		dlg := newControllableAuthDialog(2, guildOKOnSend(t, 1))
		dlg.onWaitReturn = func(context.Context) (bool, error) {
			dlg.completeAuth(nil)
			_ = w.Stop(context.Background())
			return true, nil
		}

		var err error
		w, err = NewDialogWorker(17, slog.New(slog.DiscardHandler), xnet.DefaultSession(), dlg)
		require.NoError(t, err)

		err = w.Exchange(t.Context(), guildtask.NewCreateTask(72, nil))
		require.ErrorIs(t, err, xsync.ErrStopByTrigger)
		require.NotErrorIs(t, err, ErrDesynced)
		require.Empty(t, dlg.sentPackets())
		require.Zero(t, w.SentMsgCount.Load())
		require.Zero(t, w.session.CSIndex())
	})

	t.Run("auth_rejection_returns_explicit_error_with_zero_writes", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			errAuthRejected := errors.New("handshake rejected: invalid token")
			entered := make(chan struct{}, 1)
			dlg := newControllableAuthDialog(2, guildOKOnSend(t, 1))
			dlg.onWaitEnter = func(context.Context) {
				select {
				case entered <- struct{}{}:
				default:
				}
			}

			w, err := NewDialogWorker(17, slog.New(slog.DiscardHandler), xnet.DefaultSession(), dlg,
				WithExchangeTimeout(5*time.Second),
			)
			require.NoError(t, err)

			done := make(chan error, 1)
			go func() {
				done <- w.Exchange(t.Context(), guildtask.NewCreateTask(72, nil))
			}()

			<-entered
			synctest.Wait()
			dlg.completeAuth(errAuthRejected)

			err = <-done
			require.ErrorIs(t, err, errAuthRejected)
			require.NotErrorIs(t, err, ErrDesynced)
			require.Empty(t, dlg.sentPackets())
			require.Zero(t, w.SentMsgCount.Load())
			require.Zero(t, w.session.CSIndex())

			// Retrying on the same rejected dialog fails immediately without advancing index or sending.
			err2 := w.Exchange(t.Context(), guildtask.NewDetailTask(72, nil))
			require.ErrorIs(t, err2, errAuthRejected)
			require.NotErrorIs(t, err2, ErrDesynced)
			require.Empty(t, dlg.sentPackets())
			require.Zero(t, w.SentMsgCount.Load())
			require.Zero(t, w.session.CSIndex())
		})
	})
}

func TestWorkerWaitAuthedAndReplyShareSingleBudget(t *testing.T) {
	t.Parallel()

	t.Run("auth_consumes_part_of_exchange_timeout_leaving_remainder_for_reply", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			dlg := newControllableAuthDialog(4, nil) // never replies after send
			w, err := NewDialogWorker(17, slog.New(slog.DiscardHandler), xnet.DefaultSession(), dlg,
				WithExchangeTimeout(100*time.Millisecond),
			)
			require.NoError(t, err)

			start := time.Now()
			done := make(chan error, 1)
			go func() {
				done <- w.Exchange(t.Context(), guildtask.NewDetailTask(72, nil))
			}()

			time.Sleep(70 * time.Millisecond)
			dlg.completeAuth(nil)
			synctest.Wait()

			// Sent at t=70ms; only 30ms remains for the reply.
			require.Len(t, dlg.sentPackets(), 1)
			require.Equal(t, uint32(1), w.SentMsgCount.Load())
			require.EqualValues(t, 1, w.session.CSIndex())

			err = <-done
			require.ErrorIs(t, err, ErrDesynced)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Equal(t, 100*time.Millisecond, time.Since(start))
		})
	})

	t.Run("auth_plus_reply_within_shared_budget_succeeds", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			var pendingReq *clipkt.Packet
			sentCh := make(chan *clipkt.Packet, 1)
			dlg := newControllableAuthDialog(4, func(req *clipkt.Packet, _ chan<- xnet.Pack) error {
				sentCh <- req
				return nil
			})
			w, err := NewDialogWorker(17, slog.New(slog.DiscardHandler), xnet.DefaultSession(), dlg,
				WithExchangeTimeout(100*time.Millisecond),
			)
			require.NoError(t, err)

			start := time.Now()
			gt := guildtask.NewCreateTask(72, nil)
			done := make(chan error, 1)
			go func() {
				done <- w.Exchange(t.Context(), gt)
			}()

			time.Sleep(70 * time.Millisecond)
			dlg.completeAuth(nil)
			pendingReq = <-sentCh
			time.Sleep(20 * time.Millisecond)
			dlg.recv <- mustMarshalPacket(t, &clipkt.Packet{
				Mod:     pendingReq.Mod,
				Seq:     pendingReq.Seq,
				Index:   pendingReq.Index,
				RouteId: pendingReq.RouteId,
				Obj:     pendingReq.RouteId,
				Data:    encodeGuildOK(3, clientwire.GuildRoleLeader, []clientwire.GuildParticipant{{UID: 17, SID: 1}}, nil),
			})

			require.NoError(t, <-done)
			require.Equal(t, 90*time.Millisecond, time.Since(start))
			reply, ok := gt.Reply()
			require.True(t, ok)
			require.Equal(t, clientwire.GuildCodeOK, reply.Code)
			require.EqualValues(t, 3, reply.Version)
		})
	})

	t.Run("auth_exceeding_exchange_timeout_fails_cleanly_and_worker_stays_reusable", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			dlg := newControllableAuthDialog(4, guildOKOnSend(t, 4))
			w, err := NewDialogWorker(17, slog.New(slog.DiscardHandler), xnet.DefaultSession(), dlg,
				WithExchangeTimeout(100*time.Millisecond),
			)
			require.NoError(t, err)

			start := time.Now()
			err = w.Exchange(t.Context(), guildtask.NewCreateTask(72, nil))
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.NotErrorIs(t, err, ErrDesynced)
			require.Equal(t, 100*time.Millisecond, time.Since(start))
			require.Empty(t, dlg.sentPackets())
			require.Zero(t, w.SentMsgCount.Load())
			require.Zero(t, w.session.CSIndex())

			// Late handshake completes after timeout: previous request is not sent.
			time.Sleep(50 * time.Millisecond)
			dlg.completeAuth(nil)
			synctest.Wait()
			require.Empty(t, dlg.sentPackets())
			require.Zero(t, w.SentMsgCount.Load())
			require.Zero(t, w.session.CSIndex())

			// Next request succeeds normally.
			gt := guildtask.NewCreateTask(72, nil)
			require.NoError(t, w.Exchange(t.Context(), gt))
			reply, ok := gt.Reply()
			require.True(t, ok)
			require.EqualValues(t, 4, reply.Version)
			require.Len(t, dlg.sentPackets(), 1)
			require.EqualValues(t, 1, w.session.CSIndex())
			require.Equal(t, uint32(1), w.SentMsgCount.Load())
		})
	})

	t.Run("caller_ctx_tighter_than_exchange_timeout_caps_shared_budget", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			dlg := newControllableAuthDialog(4, nil)
			w, err := NewDialogWorker(17, slog.New(slog.DiscardHandler), xnet.DefaultSession(), dlg,
				WithExchangeTimeout(200*time.Millisecond),
			)
			require.NoError(t, err)

			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
			defer cancel()

			start := time.Now()
			done := make(chan error, 1)
			go func() {
				done <- w.Exchange(ctx, guildtask.NewDetailTask(72, nil))
			}()

			time.Sleep(30 * time.Millisecond)
			dlg.completeAuth(nil)
			synctest.Wait()

			err = <-done
			require.ErrorIs(t, err, ErrDesynced)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Equal(t, 40*time.Millisecond, time.Since(start))
			require.Len(t, dlg.sentPackets(), 1)
		})
	})

	t.Run("direct_sendContext_still_bounded_by_exchange_timeout", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			dlg := newControllableAuthDialog(2, nil)
			w, err := NewDialogWorker(17, slog.New(slog.DiscardHandler), xnet.DefaultSession(), dlg,
				WithExchangeTimeout(80*time.Millisecond),
			)
			require.NoError(t, err)

			start := time.Now()
			pkt, err := w.sendContext(t.Context(), guildtask.NewDetailTask(72, nil))
			require.Nil(t, pkt)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.NotErrorIs(t, err, ErrDesynced)
			require.Equal(t, 80*time.Millisecond, time.Since(start))
			require.Empty(t, dlg.sentPackets())
			require.Zero(t, w.SentMsgCount.Load())
			require.Zero(t, w.session.CSIndex())
		})
	})
}

type legacyOnlyDialog struct {
	recv      chan xnet.Pack
	sent      []*clipkt.Packet
	sendErr   error
	onSend    func(req *clipkt.Packet, recv chan<- xnet.Pack) error
	waitCalls atomic.Int32
}

func (d *legacyOnlyDialog) ID() uint64 { return 2 }

func (d *legacyOnlyDialog) WaitAuthed() {
	d.waitCalls.Add(1)
	panic("legacy dialog without WaitAuthedContext must not trigger WaitAuthed")
}

func (d *legacyOnlyDialog) Send(raw xnet.Pack) error {
	if d.sendErr != nil {
		return d.sendErr
	}
	p := new(clipkt.Packet)
	if err := proto.Unmarshal(raw, p); err != nil {
		return err
	}
	d.sent = append(d.sent, p)
	if d.onSend != nil {
		return d.onSend(p, d.recv)
	}
	return nil
}

func (d *legacyOnlyDialog) Receive() <-chan xnet.Pack { return d.recv }

func TestWorkerPreservesLegacyDialogAndPostSendDesync(t *testing.T) {
	t.Parallel()

	t.Run("legacy_dialog_without_WaitAuthedContext_still_works", func(t *testing.T) {
		t.Parallel()

		dlg := &legacyOnlyDialog{
			recv:   make(chan xnet.Pack, 2),
			onSend: guildOKOnSend(t, 5),
		}
		w, err := NewDialogWorker(17, slog.New(slog.DiscardHandler), xnet.DefaultSession(), dlg)
		require.NoError(t, err)

		gt := guildtask.NewCreateTask(72, nil)
		require.NoError(t, w.Exchange(t.Context(), gt))
		reply, ok := gt.Reply()
		require.True(t, ok)
		require.EqualValues(t, 5, reply.Version)
		require.Len(t, dlg.sent, 1)
		require.Zero(t, dlg.waitCalls.Load())
	})

	t.Run("post_send_error_still_latches_R65_desync", func(t *testing.T) {
		t.Parallel()

		errSendRejected := errors.New("send rejected: unauthed")
		dlg := &legacyOnlyDialog{
			recv:    make(chan xnet.Pack, 2),
			sendErr: errSendRejected,
		}
		w, err := NewDialogWorker(17, slog.New(slog.DiscardHandler), xnet.DefaultSession(), dlg)
		require.NoError(t, err)

		err = w.Exchange(t.Context(), guildtask.NewDetailTask(72, nil))
		require.ErrorIs(t, err, ErrDesynced)
		require.ErrorIs(t, err, errSendRejected)
		require.EqualValues(t, 1, w.session.CSIndex())
		require.Equal(t, uint32(1), w.SentMsgCount.Load())

		// Desynced worker retains first error and blocks reuse.
		err2 := w.Exchange(t.Context(), guildtask.NewDetailTask(72, nil))
		require.ErrorIs(t, err2, ErrDesynced)
		require.ErrorIs(t, err2, errSendRejected)
		require.EqualValues(t, 1, w.session.CSIndex())
		require.Equal(t, uint32(1), w.SentMsgCount.Load())
	})
}
