package client_test

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	clipkt "github.com/go-pantheon/roma/gen/api/client/packet"
	"github.com/go-pantheon/roma/mercury/client"
	"github.com/go-pantheon/roma/pkg/clientwire"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type stubDialog struct {
	xnet.ClientDialog
	recv   chan xnet.Pack
	onSend func(*clipkt.Packet, chan<- xnet.Pack) error
}

func (d *stubDialog) Send(raw xnet.Pack) error {
	p := new(clipkt.Packet)
	if err := proto.Unmarshal(raw, p); err != nil {
		return err
	}
	if d.onSend != nil {
		return d.onSend(p, d.recv)
	}
	return nil
}

func (d *stubDialog) Receive() <-chan xnet.Pack { return d.recv }

func TestFacadeWorksWithoutGlobalConfig(t *testing.T) {
	t.Parallel()

	// Note: core.Init is intentionally NOT called in this package.
	dlg := &stubDialog{
		recv: make(chan xnet.Pack, 4),
		onSend: func(req *clipkt.Packet, recv chan<- xnet.Pack) error {
			notice, err := proto.Marshal(&clipkt.Packet{
				Mod:  clientwire.AnnouncementMod,
				Seq:  clientwire.AnnouncementSeq,
				Data: []byte("门面测试公告"),
			})
			if err != nil {
				return err
			}
			recv <- notice

			reply, err := proto.Marshal(&clipkt.Packet{
				Mod:     req.Mod,
				Seq:     req.Seq,
				Index:   req.Index,
				RouteId: req.RouteId,
				Obj:     req.RouteId,
				Data:    clientwire.EncodeGuildErrorReply(clientwire.GuildCodeUnavailable),
			})
			if err != nil {
				return err
			}
			recv <- reply
			return nil
		},
	}

	cli, err := client.New(client.Config{
		UID:     17,
		Logger:  slog.New(slog.DiscardHandler),
		Session: xnet.DefaultSession(),
		Dialog:  dlg,
	})
	require.NoError(t, err)
	defer func() { _ = cli.Stop(t.Context()) }()

	got, err := cli.GuildDetail(t.Context(), 72)
	require.NoError(t, err)
	require.Equal(t, clientwire.GuildCodeUnavailable, got.Code)
	require.Len(t, cli.Notices(), 1)
	require.Equal(t, "门面测试公告", cli.Notices()[0].Text)
	require.Equal(t, uint32(1), cli.SentCount())
	require.Equal(t, uint32(1), cli.RecvCount())
	require.Equal(t, uint32(1), cli.NoticeCount())
}

func TestFacadeReentrantCallbackAndConcurrentBusyFailFast(t *testing.T) {
	t.Parallel()

	var cli *client.Client
	var reentrantDetailErr error
	var reentrantRecvErr error
	var snapshotInCallback int

	dlg := &stubDialog{
		recv: make(chan xnet.Pack, 4),
		onSend: func(req *clipkt.Packet, recv chan<- xnet.Pack) error {
			notice, err := proto.Marshal(&clipkt.Packet{
				Mod:  clientwire.AnnouncementMod,
				Seq:  clientwire.AnnouncementSeq,
				Data: []byte("可重入测试公告"),
			})
			if err != nil {
				return err
			}
			recv <- notice
			reply, err := proto.Marshal(&clipkt.Packet{
				Mod:     req.Mod,
				Seq:     req.Seq,
				Index:   req.Index,
				RouteId: req.RouteId,
				Obj:     req.RouteId,
				Data:    clientwire.EncodeGuildErrorReply(clientwire.GuildCodeUnavailable),
			})
			if err != nil {
				return err
			}
			recv <- reply
			return nil
		},
	}

	var err error
	cli, err = client.New(client.Config{
		UID:         17,
		Logger:      slog.New(slog.DiscardHandler),
		Dialog:      dlg,
		NoticeLimit: 2,
		OnNotice: func(_ client.Notice) {
			// Reading bounded Notices() inside callback must not deadlock.
			snapshotInCallback = len(cli.Notices())
			// Reentrant exchange / receive must fail fast with ErrBusy instead of deadlocking.
			_, reentrantDetailErr = cli.GuildDetail(context.Background(), 72)
			_, reentrantRecvErr = cli.ReceiveNotice(context.Background())
		},
	})
	require.NoError(t, err)
	defer func() { _ = cli.Stop(t.Context()) }()

	got, err := cli.GuildDetail(t.Context(), 72)
	require.NoError(t, err)
	require.Equal(t, clientwire.GuildCodeUnavailable, got.Code)
	require.Equal(t, 1, snapshotInCallback)
	require.ErrorIs(t, reentrantDetailErr, client.ErrBusy)
	require.ErrorIs(t, reentrantRecvErr, client.ErrBusy)

	// Idle ReceiveNotice works when no request is in flight, and concurrent call fails fast with ErrBusy.
	idleDlg := &stubDialog{recv: make(chan xnet.Pack, 2)}
	idleCli, err := client.New(client.Config{
		UID:             18,
		Logger:          slog.New(slog.DiscardHandler),
		Dialog:          idleDlg,
		ExchangeTimeout: time.Second,
	})
	require.NoError(t, err)
	defer func() { _ = idleCli.Stop(t.Context()) }()

	inFlight := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(inFlight)
		n, recvErr := idleCli.ReceiveNotice(t.Context())
		if recvErr == nil && n.Text != "空闲公告" {
			recvErr = context.Canceled
		}
		done <- recvErr
	}()
	<-inFlight
	// Poll briefly until ReceiveNotice is active, then verify concurrent call returns ErrBusy.
	deadline := time.Now().Add(time.Second)
	for {
		_, busyErr := idleCli.GuildDetail(t.Context(), 72)
		if errors.Is(busyErr, client.ErrBusy) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for ErrBusy on concurrent client call")
		}
		time.Sleep(time.Millisecond)
	}
	wire, err := proto.Marshal(&clipkt.Packet{
		Mod:  clientwire.AnnouncementMod,
		Seq:  clientwire.AnnouncementSeq,
		Data: []byte("空闲公告"),
	})
	require.NoError(t, err)
	idleDlg.recv <- wire
	require.NoError(t, <-done)
}

func TestFacadeRejectsSendAfterStop(t *testing.T) {
	t.Parallel()

	sent := 0
	dlg := &stubDialog{
		recv: make(chan xnet.Pack, 2),
		onSend: func(_ *clipkt.Packet, _ chan<- xnet.Pack) error {
			sent++
			return nil
		},
	}
	cli, err := client.New(client.Config{
		UID:    17,
		Logger: slog.New(slog.DiscardHandler),
		Dialog: dlg,
	})
	require.NoError(t, err)
	require.NoError(t, cli.Stop(t.Context()))

	_, err = cli.CreateGuild(t.Context(), 72)
	require.Error(t, err)
	_, err = cli.ReceiveNotice(t.Context())
	require.Error(t, err)
	require.Zero(t, sent)
	require.Zero(t, cli.SentCount())
}
