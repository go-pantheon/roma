package worker

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/mercury/internal/conf"
	"github.com/go-pantheon/roma/mercury/internal/core"
	"github.com/go-pantheon/roma/mercury/internal/job"
	"github.com/go-pantheon/roma/mercury/internal/job/system"
	"github.com/go-pantheon/roma/mercury/internal/task"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestMain(m *testing.M) {
	core.Init(&conf.Bootstrap{App: &conf.App{
		WorkMinInterval:   durationpb.New(time.Millisecond),
		HeartbeatInterval: durationpb.New(time.Hour),
	}}, slog.Default())
	m.Run()
}

func TestRunHeartbeatResult(t *testing.T) {
	t.Parallel()
	for _, code := range []msg.SCHeartbeat_Code{msg.SCHeartbeat_ErrTime, msg.SCHeartbeat_Succeeded} {
		t.Run(code.String(), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			w := NewWorker(42, slog.Default())
			req := system.NewHeartbeatTask()
			p := req.CSPacket()
			var err error
			p.Data, err = proto.Marshal(&msg.SCHeartbeat{Code: code, ServerTime: 100})
			require.NoError(t, err)
			wire, err := proto.Marshal(p)
			require.NoError(t, err)
			d := &loopDialog{reply: make(chan xnet.Pack, 1)}
			d.reply <- wire
			w.dialog = d
			tasks := []task.Taskable{req}
			if code == msg.SCHeartbeat_ErrTime {
				tasks = append(tasks, system.NewHeartbeatTask())
			}
			err = w.Run(ctx, []*job.Job{{Tasks: tasks}})
			require.Equal(t, 1, d.sent)
			require.Equal(t, uint32(1), w.RecvMsgCount.Load())
			if code == msg.SCHeartbeat_ErrTime {
				require.ErrorContains(t, err, "failed. code=2")
				require.False(t, w.completed.Load())
			} else {
				require.NoError(t, err)
				require.True(t, w.completed.Load())
			}
		})
	}

	t.Run("incomplete fragment", func(t *testing.T) {
		t.Parallel()
		w := NewWorker(42, slog.Default())
		w.dialog = &loopDialog{}
		first := fragment{system.NewHeartbeatTask(), 0}
		err := w.Run(t.Context(), []*job.Job{{Tasks: []task.Taskable{first}}})
		require.ErrorContains(t, err, "incomplete fragment sequence")
		require.False(t, w.completed.Load())
	})

	t.Run("cancel while waiting for reply", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w := NewWorker(42, slog.Default())
			d := &loopDialog{reply: make(chan xnet.Pack)}
			w.dialog = d
			result := make(chan error, 1)
			go func() {
				result <- w.Run(ctx, []*job.Job{{Tasks: []task.Taskable{
					system.NewHeartbeatTask(), system.NewHeartbeatTask(),
				}}})
			}()
			// The first task awaits a reply and the second awaits dispatch.
			time.Sleep(3 * time.Millisecond)
			synctest.Wait()
			require.Equal(t, 1, d.sent)
			now := time.Now()
			cancel()
			require.ErrorIs(t, <-result, context.Canceled)
			require.Equal(t, now, time.Now())
			require.False(t, w.completed.Load())
		})
	})
}

func TestRunSessionAlreadyCanceled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w := sender(42)
	require.ErrorIs(t, w.RunSession(ctx, nil), context.Canceled)
	require.Nil(t, w.tcpCli)
}
