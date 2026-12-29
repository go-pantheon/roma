package data

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/roma/pkg/multicast"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type pipeRespScript struct {
	expectedPublishes int
	replies           []string
	closeAfterReplies bool
}

type pipeRespServer struct {
	dialCount atomic.Int64
	pubCount  atomic.Int64

	wg sync.WaitGroup
}

func newPipeRedisClient(t *testing.T, script pipeRespScript) (*redis.Client, *pipeRespServer) {
	t.Helper()

	srv := &pipeRespServer{}
	client := redis.NewClient(&redis.Options{
		Addr:            "pipe",
		Protocol:        2,
		DisableIdentity: true,
		MaxRetries:      3,
		DialTimeout:     2 * time.Second,
		ReadTimeout:     2 * time.Second,
		WriteTimeout:    2 * time.Second,
		Dialer: func(_ context.Context, _, _ string) (net.Conn, error) {
			srv.dialCount.Add(1)
			cConn, sConn := net.Pipe()
			srv.wg.Add(1)
			go func() {
				defer srv.wg.Done()
				srv.serve(sConn, script)
			}()
			return cConn, nil
		},
	})

	wrapped, cleanup, err := withPublishHook(client, func() { _ = client.Close() }, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanup()
		srv.wg.Wait()
	})
	return wrapped.(*redis.Client), srv
}

func (s *pipeRespServer) serve(conn net.Conn, script pipeRespScript) {
	defer func() { _ = conn.Close() }()

	br := bufio.NewReader(conn)
	pubRead := 0

	for {
		args, err := readRESPArray(br)
		if err != nil {
			return
		}
		if len(args) == 0 {
			return
		}

		cmd := strings.ToUpper(args[0])
		switch cmd {
		case "HELLO":
			if _, err := io.WriteString(conn, "-ERR unknown command 'HELLO'\r\n"); err != nil {
				return
			}
		case "CLIENT":
			if _, err := io.WriteString(conn, "+OK\r\n"); err != nil {
				return
			}
		case "PUBLISH":
			s.pubCount.Add(1)
			pubRead++
			// Read the whole pipeline before replying or closing so net.Pipe never deadlocks.
			if pubRead < script.expectedPublishes {
				continue
			}
			for _, reply := range script.replies {
				if _, err := io.WriteString(conn, reply); err != nil {
					return
				}
			}
			if script.closeAfterReplies {
				return
			}
			pubRead = 0
		default:
			if _, err := io.WriteString(conn, "-ERR unexpected command\r\n"); err != nil {
				return
			}
		}
	}
}

func readRESPArray(br *bufio.Reader) ([]string, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimSuffix(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return nil, errors.New("expected RESP array")
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil || n < 0 {
		return nil, errors.New("invalid RESP array length")
	}
	args := make([]string, n)
	for i := range n {
		hdr, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimSuffix(hdr, "\r\n")
		if !strings.HasPrefix(hdr, "$") {
			return nil, errors.New("expected RESP bulk string")
		}
		size, err := strconv.Atoi(hdr[1:])
		if err != nil || size < 0 {
			return nil, errors.New("invalid RESP bulk length")
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(br, buf); err != nil {
			return nil, err
		}
		args[i] = string(buf[:size])
	}
	return args, nil
}

func TestPublishBatchPipeRESP(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.DiscardHandler)

	t.Run("first_zero_then_eof_no_retry", func(t *testing.T) {
		t.Parallel()
		rdb, srv := newPipeRedisClient(t, pipeRespScript{
			expectedPublishes: 3,
			replies:           []string{":0\r\n"},
			closeAfterReplies: true,
		})
		mgr := NewPubSubManager(rdb, logger)
		report, err := mgr.PublishBatch(t.Context(), map[string][]byte{
			"gw-a": []byte("a"),
			"gw-b": []byte("b"),
			"gw-c": []byte("c"),
		})
		require.ErrorIs(t, err, io.EOF)
		require.Equal(t, multicast.Report{Confirmed: 1, Rejected: 0, Unknown: 2}, report)
		require.Equal(t, int64(1), srv.dialCount.Load())
		require.Equal(t, int64(3), srv.pubCount.Load())
	})

	t.Run("all_confirmed_including_zero", func(t *testing.T) {
		t.Parallel()
		rdb, srv := newPipeRedisClient(t, pipeRespScript{
			expectedPublishes: 2,
			replies:           []string{":0\r\n", ":3\r\n"},
		})
		mgr := NewPubSubManager(rdb, logger)
		report, err := mgr.PublishBatch(t.Context(), map[string][]byte{
			"gw-a": []byte("a"),
			"gw-b": []byte("b"),
		})
		require.NoError(t, err)
		require.Equal(t, multicast.Report{Confirmed: 2}, report)
		require.Equal(t, int64(1), srv.dialCount.Load())
		require.Equal(t, int64(2), srv.pubCount.Load())
	})

	t.Run("mixed_confirmed_and_redis_errors", func(t *testing.T) {
		t.Parallel()
		rdb, _ := newPipeRedisClient(t, pipeRespScript{
			expectedPublishes: 3,
			replies:           []string{":0\r\n", "-NOPERM no permission\r\n", ":2\r\n"},
		})
		mgr := NewPubSubManager(rdb, logger)
		report, err := mgr.PublishBatch(t.Context(), map[string][]byte{
			"gw-a": []byte("a"),
			"gw-b": []byte("b"),
			"gw-c": []byte("c"),
		})
		require.Error(t, err)
		require.Equal(t, multicast.Report{Confirmed: 2, Rejected: 1, Unknown: 0}, report)
	})

	t.Run("mixed_confirmed_rejected_and_eof", func(t *testing.T) {
		t.Parallel()
		rdb, srv := newPipeRedisClient(t, pipeRespScript{
			expectedPublishes: 3,
			replies:           []string{":0\r\n", "-ERR failed\r\n"},
			closeAfterReplies: true,
		})
		mgr := NewPubSubManager(rdb, logger)
		report, err := mgr.PublishBatch(t.Context(), map[string][]byte{
			"gw-a": []byte("a"),
			"gw-b": []byte("b"),
			"gw-c": []byte("c"),
		})
		require.Error(t, err)
		require.Equal(t, multicast.Report{Confirmed: 1, Rejected: 1, Unknown: 1}, report)
		require.Equal(t, int64(1), srv.dialCount.Load())
	})

	t.Run("redis_nil_is_unknown_not_rejected", func(t *testing.T) {
		t.Parallel()
		rdb, _ := newPipeRedisClient(t, pipeRespScript{
			expectedPublishes: 2,
			replies:           []string{"$-1\r\n", ":0\r\n"},
		})
		mgr := NewPubSubManager(rdb, logger)
		report, err := mgr.PublishBatch(t.Context(), map[string][]byte{
			"gw-a": []byte("a"),
			"gw-b": []byte("b"),
		})
		require.ErrorIs(t, err, redis.Nil)
		require.Equal(t, multicast.Report{Confirmed: 1, Rejected: 0, Unknown: 1}, report)
	})
}

type minimalStubRedis struct {
	redis.UniversalClient

	enqueueErr    error
	execErr       error
	cmdErrs       []error
	pipelineCalls int
	enqueued      int
	execCalls     int
}

func (s *minimalStubRedis) Pipeline() redis.Pipeliner {
	s.pipelineCalls++
	return &minimalStubPipeline{rdb: s}
}

type minimalStubPipeline struct {
	redis.Pipeliner // intentionally nil to ensure Discard is never called

	rdb  *minimalStubRedis
	cmds []redis.Cmder
}

func (p *minimalStubPipeline) Publish(_ context.Context, _ string, _ any) *redis.IntCmd {
	p.rdb.enqueued++
	cmd := redis.NewIntResult(0, p.rdb.enqueueErr)
	p.cmds = append(p.cmds, cmd)
	return cmd
}

func (p *minimalStubPipeline) Exec(_ context.Context) ([]redis.Cmder, error) {
	p.rdb.execCalls++
	for i, err := range p.rdb.cmdErrs {
		if i < len(p.cmds) {
			p.cmds[i].SetErr(err)
		}
	}
	return p.cmds, p.rdb.execErr
}

func TestPublishBatchStub(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.DiscardHandler)

	t.Run("empty_payloads_noop", func(t *testing.T) {
		t.Parallel()
		for _, payloads := range []map[string][]byte{nil, {}} {
			stub := &minimalStubRedis{}
			mgr := NewPubSubManager(stub, logger)
			report, err := mgr.PublishBatch(t.Context(), payloads)
			require.NoError(t, err)
			require.Zero(t, report)
			require.Zero(t, stub.pipelineCalls)
			require.Zero(t, stub.execCalls)
		}
	})

	t.Run("enqueue_error_no_exec", func(t *testing.T) {
		t.Parallel()
		sentinel := errors.New("enqueue failed")
		stub := &minimalStubRedis{enqueueErr: sentinel}
		mgr := NewPubSubManager(stub, logger)
		report, err := mgr.PublishBatch(t.Context(), map[string][]byte{
			"gw-a": []byte("a"),
			"gw-b": []byte("b"),
		})
		require.ErrorIs(t, err, sentinel)
		require.Zero(t, report)
		require.Equal(t, 1, stub.pipelineCalls)
		require.Equal(t, 1, stub.enqueued)
		require.Zero(t, stub.execCalls)
	})

	t.Run("exec_error_all_cmds_nil_conservative_unknown", func(t *testing.T) {
		t.Parallel()
		sentinel := errors.New("exec failed")
		stub := &minimalStubRedis{execErr: sentinel}
		mgr := NewPubSubManager(stub, logger)
		report, err := mgr.PublishBatch(t.Context(), map[string][]byte{
			"gw-a": []byte("a"),
			"gw-b": []byte("b"),
		})
		require.ErrorIs(t, err, sentinel)
		require.Equal(t, multicast.Report{Unknown: 2}, report)
		require.Equal(t, 1, stub.execCalls)
	})

	t.Run("stub_redis_nil_not_rejected", func(t *testing.T) {
		t.Parallel()
		stub := &minimalStubRedis{
			cmdErrs: []error{redis.Nil},
			execErr: redis.Nil,
		}
		mgr := NewPubSubManager(stub, logger)
		report, err := mgr.PublishBatch(t.Context(), map[string][]byte{
			"gw-a": []byte("a"),
		})
		require.ErrorIs(t, err, redis.Nil)
		require.Equal(t, multicast.Report{Unknown: 1}, report)
	})

	t.Run("stub_transport_err_then_unstamped_cmd_conservative_unknown", func(t *testing.T) {
		t.Parallel()
		stub := &minimalStubRedis{
			cmdErrs: []error{io.EOF, nil},
			execErr: io.EOF,
		}
		mgr := NewPubSubManager(stub, logger)
		report, err := mgr.PublishBatch(t.Context(), map[string][]byte{
			"gw-a": []byte("a"),
			"gw-b": []byte("b"),
		})
		require.ErrorIs(t, err, io.EOF)
		require.Equal(t, multicast.Report{Unknown: 2}, report)
	})
}

func TestPublishPipeRESP(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.DiscardHandler)

	t.Run("lost_reply_eof_no_retry_unknown", func(t *testing.T) {
		t.Parallel()
		rdb, srv := newPipeRedisClient(t, pipeRespScript{
			expectedPublishes: 1,
			// A partial frame blocks the pipe writer until the reader starts,
			// so closing now produces EOF rather than a failed SetReadDeadline.
			replies:           []string{":"},
			closeAfterReplies: true,
		})
		mgr := NewPubSubManager(rdb, logger)
		err := mgr.Publish(t.Context(), "gw-a", []byte("a"))
		require.ErrorIs(t, err, io.EOF)
		require.ErrorContains(t, err, "publish outcome unknown:")
		require.Equal(t, int64(1), srv.dialCount.Load())
		require.Equal(t, int64(1), srv.pubCount.Load())
	})

	t.Run("closed_before_any_reply", func(t *testing.T) {
		t.Parallel()
		rdb, srv := newPipeRedisClient(t, pipeRespScript{
			expectedPublishes: 1,
			closeAfterReplies: true,
		})
		err := NewPubSubManager(rdb, logger).Publish(t.Context(), "gw-a", []byte("a"))
		require.ErrorContains(t, err, "publish outcome unknown:")
		require.True(t, errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe), "missing transport cause: %v", err)
		require.Equal(t, int64(1), srv.dialCount.Load())
		require.Equal(t, int64(1), srv.pubCount.Load())
	})

	t.Run("zero_subscribers_confirmed", func(t *testing.T) {
		t.Parallel()
		rdb, srv := newPipeRedisClient(t, pipeRespScript{
			expectedPublishes: 1,
			replies:           []string{":0\r\n"},
		})
		mgr := NewPubSubManager(rdb, logger)
		err := mgr.Publish(t.Context(), "gw-a", []byte("a"))
		require.NoError(t, err)
		require.Equal(t, int64(1), srv.dialCount.Load())
		require.Equal(t, int64(1), srv.pubCount.Load())
	})

	t.Run("explicit_redis_rejection_preserves_error", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name  string
			reply string
			want  string
		}{
			{name: "noperm", reply: "-NOPERM no permission\r\n", want: "NOPERM no permission"},
			{name: "readonly_no_retry", reply: "-READONLY replica\r\n", want: "READONLY replica"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				rdb, srv := newPipeRedisClient(t, pipeRespScript{
					expectedPublishes: 1,
					replies:           []string{tc.reply},
				})
				mgr := NewPubSubManager(rdb, logger)
				err := mgr.Publish(t.Context(), "gw-a", []byte("a"))
				require.Error(t, err)
				var redisErr redis.Error
				require.ErrorAs(t, err, &redisErr)
				require.Equal(t, tc.want, err.Error())
				require.Equal(t, int64(1), srv.dialCount.Load())
				require.Equal(t, int64(1), srv.pubCount.Load())
			})
		}
	})

	t.Run("redis_nil_unknown_wraps_error_chain", func(t *testing.T) {
		t.Parallel()
		rdb, srv := newPipeRedisClient(t, pipeRespScript{
			expectedPublishes: 1,
			replies:           []string{"$-1\r\n"},
		})
		mgr := NewPubSubManager(rdb, logger)
		err := mgr.Publish(t.Context(), "gw-a", []byte("a"))
		require.ErrorIs(t, err, redis.Nil)
		require.ErrorContains(t, err, "publish outcome unknown:")
		require.Equal(t, int64(1), srv.dialCount.Load())
		require.Equal(t, int64(1), srv.pubCount.Load())
	})
}
