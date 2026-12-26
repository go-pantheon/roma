package wire

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	tcpframe "github.com/go-pantheon/fabrica-net/tcp/frame"
	wsframe "github.com/go-pantheon/fabrica-net/websocket/frame"
	"github.com/go-pantheon/fabrica-net/websocket/wsconn"
	"github.com/go-pantheon/fabrica-net/xnet"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	mod "github.com/go-pantheon/roma/gen/api/client/module"
	pkt "github.com/go-pantheon/roma/gen/api/client/packet"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestLocalOnly(t *testing.T) {
	t.Parallel()
	for _, addr := range []string{"localhost:80", "127.0.0.2:80", "127.0.0.1:0", "127.0.0.1:80/path", "127.0.0.1:65536"} {
		_, err := Dial(t.Context(), addr, true, 82, "sample")
		require.EqualError(t, err, "invalid local gateway or login")
	}
}

func receive(t *testing.T, codec xnet.Codec, body proto.Message) *pkt.Packet {
	t.Helper()
	b, free, err := codec.Decode()
	require.NoError(t, err)
	defer free()
	p := new(pkt.Packet)
	require.NoError(t, proto.Unmarshal(b, p))
	require.NoError(t, proto.Unmarshal(p.Data, body))
	return p
}

func reply(t *testing.T, codec xnet.Codec, p *pkt.Packet, body proto.Message) {
	t.Helper()
	data, err := proto.Marshal(body)
	require.NoError(t, err)
	p.Data = data
	b, err := proto.Marshal(p)
	require.NoError(t, err)
	require.NoError(t, codec.Encode(b))
}

func peer(t *testing.T, web bool) (*Client, xnet.Codec) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	sockets := make(chan *websocket.Conn, 1)
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gate" || r.Header.Get("Origin") != "http://127.0.0.1" {
			http.Error(w, "bad request", 400)
			return
		}
		u := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		sock, err := u.Upgrade(w, r, nil)
		if err == nil {
			sockets <- sock
		}
	}))
	if web {
		s.Start()
		t.Cleanup(s.Close)
	} else {
		t.Cleanup(func() { require.NoError(t, s.Listener.Close()) })
	}
	addr := s.Listener.Addr().String()
	ready := make(chan *Client, 1)
	go func() {
		c, err := Dial(ctx, addr, web, 82, "sample")
		if err != nil {
			t.Errorf("login: %v", err)
		}
		ready <- c
	}()
	var codec xnet.Codec
	deadline, _ := ctx.Deadline()
	if web {
		select {
		case sock := <-sockets:
			t.Cleanup(func() { require.NoError(t, sock.Close()) })
			require.NoError(t, sock.SetReadDeadline(deadline))
			codec = wsframe.New(wsconn.NewWebSocketConn(sock))
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	} else {
		l := s.Listener.(*net.TCPListener)
		require.NoError(t, l.SetDeadline(deadline))
		conn, err := l.Accept()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, conn.Close()) })
		require.NoError(t, conn.SetDeadline(deadline))
		codec = tcpframe.New(conn)
	}
	in := new(msg.CSHandshake)
	q := receive(t, codec, in)
	require.True(t, in.Token == "sample" && in.Timestamp > 0)
	require.Equal(t, int32(82), q.ConnId)
	require.Equal(t, int32(seq.SystemSeq_Handshake), q.Seq)
	reply(t, codec, &pkt.Packet{Seq: q.Seq}, &msg.SCHandshake{Timestamp: 1, StartIndex: 7})
	c := <-ready
	require.NotNil(t, c)
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	return c, codec
}

func TestDetail(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"tcp", "ws", "duplicate", "route", "obj", "conn", "mod", "seq", "owner", "kind", "member", "invite", "request", "created", "code", "timeout", "overlap"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			c, codec := peer(t, mode == "ws")
			for index := int32(8); index <= 9; index++ {
				done := make(chan error, 1)
				limit := time.Second
				if index == 9 && mode == "timeout" {
					limit = 100 * time.Millisecond
				}
				go func() { done <- c.Detail(time.Now().Add(limit), 72, 17, 123) }()
				in := new(msg.CSRoomDetail)
				q := receive(t, codec, in)
				require.Equal(t, int64(72), in.RoomId)
				require.Equal(t, int64(72), q.RouteId)
				require.Equal(t, int32(mod.ModuleID_Room), q.Mod)
				require.Equal(t, int32(seq.RoomSeq_RoomDetail), q.Seq)
				require.Equal(t, int32(82), q.ConnId)
				require.Equal(t, index, q.Index)
				q.Obj = 72
				variant := mode
				if index == 8 {
					variant = "valid"
				}
				if variant == "overlap" {
					require.Error(t, c.Detail(time.Now().Add(limit), 72, 17, 123))
				} else if variant != "timeout" {
					reply(t, codec, q, detailReply(variant, q))
				}
				err := <-done
				if index == 8 || mode == "tcp" || mode == "ws" {
					require.NoError(t, err)
					continue
				}
				require.Error(t, err)
				if mode == "timeout" {
					var e net.Error
					require.ErrorAs(t, err, &e)
					require.True(t, e.Timeout())
				}
				_, _, err = codec.Decode()
				require.ErrorIs(t, err, io.EOF)
			}
		})
	}
}

func detailReply(mode string, q *pkt.Packet) *msg.SCRoomDetail {
	room := &msg.RoomProto{Basic: &msg.RoomBasicProto{Id: 72, RoomType: 4, CreatedAt: 123, Creator: &msg.UserBasicProto{Id: "17"}}}
	out := &msg.SCRoomDetail{Code: msg.SCRoomDetail_Succeeded, Room: room}
	switch mode {
	case "obj":
		q.Obj++
	case "conn":
		q.ConnId++
	case "mod":
		q.Mod++
	case "seq":
		q.Seq++
	case "owner":
		room.Basic.Creator.Id = "18"
	case "kind":
		room.Basic.RoomType++
	case "duplicate":
		q.Index--
	case "route":
		q.RouteId++
	case "member":
		room.Members = map[int64]*msg.RoomMemberProto{17: {}}
	case "invite":
		room.Invitees = []int64{82}
	case "request":
		room.Requests = []int64{82}
	case "created":
		room.Basic.CreatedAt++
	case "code":
		out.Code = msg.SCRoomDetail_ErrRoomNotFound
	}
	return out
}

func TestWindowFull(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"tcp", "ws", "mod", "seq", "obj", "conn", "duplicate", "route", "fragment", "originalMod", "originalSeq", "message"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			c, codec := peer(t, mode == "ws")
			done := make(chan error, 1)
			detail := func() { done <- c.Detail(time.Now().Add(time.Second), 72, 17, 123) }
			go detail()
			q := receive(t, codec, new(msg.CSRoomDetail))
			require.Equal(t, int32(8), q.Index)
			body := &msg.SCServerUnexpectedErr{Mod: q.Mod, Seq: q.Seq, Msg: "room_command_window_full"}
			q.Mod, q.Seq, q.Obj = int32(mod.ModuleID_System), int32(seq.SystemSeq_ServerUnexpectedErr), 72
			switch mode {
			case "mod":
				q.Mod++
			case "seq":
				q.Seq++
			case "obj":
				q.Obj++
			case "conn":
				q.ConnId++
			case "duplicate":
				q.Index--
			case "route":
				q.RouteId++
			case "fragment":
				q.FragCount = 2
			case "originalMod":
				body.Mod++
			case "originalSeq":
				body.Seq++
			case "message":
				body.Msg += " "
			}
			reply(t, codec, q, body)
			err := <-done
			if mode != "tcp" && mode != "ws" {
				require.Error(t, err)
				require.NotErrorIs(t, err, ErrWindowFull)
				_, _, err = codec.Decode()
				require.ErrorIs(t, err, io.EOF)
				return
			}
			require.ErrorIs(t, err, ErrWindowFull)
			go detail()
			next := receive(t, codec, new(msg.CSRoomDetail))
			require.Equal(t, int32(9), next.Index)
			next.Obj = 72
			reply(t, codec, next, detailReply("valid", next))
			require.NoError(t, <-done)
		})
	}
}
