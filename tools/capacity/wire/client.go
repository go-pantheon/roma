package wire

import (
	"context"
	"errors"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"

	tcpframe "github.com/go-pantheon/fabrica-net/tcp/frame"
	wsframe "github.com/go-pantheon/fabrica-net/websocket/frame"
	"github.com/go-pantheon/fabrica-net/websocket/wsconn"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/compress"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	mod "github.com/go-pantheon/roma/gen/api/client/module"
	pkt "github.com/go-pantheon/roma/gen/api/client/packet"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"
)

var ErrWindowFull = errors.New("room_command_window_full")

type Client struct {
	conn      net.Conn
	codec     xnet.Codec
	closeConn func() error
	mu        sync.Mutex
	id, index int32
}

func Dial(ctx context.Context, addr string, web bool, uid int64, token string) (*Client, error) {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil || ap.Addr().String() != "127.0.0.1" || ap.Port() == 0 || uid <= 0 || uid > math.MaxInt32 || token == "" {
		return nil, errors.New("invalid local gateway or login")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c, err := connect(ctx, ap.String(), web)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	c.id = int32(uid)
	deadline, _ := ctx.Deadline()
	q := &pkt.Packet{Seq: int32(seq.SystemSeq_Handshake), ConnId: c.id}
	out := new(msg.SCHandshake)
	// Janus returns only Mod and Seq in the handshake header.
	err = c.exchange(deadline, q, &msg.CSHandshake{Token: token, Timestamp: time.Now().Unix()}, &pkt.Packet{Seq: q.Seq}, out)
	if !stop() || ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil || out.Timestamp <= 0 || out.StartIndex <= 0 {
		if err == nil {
			err = errors.New("invalid handshake")
		}
		return nil, errors.Join(err, c.Close())
	}
	c.index = out.StartIndex
	return c, nil
}

func connect(ctx context.Context, addr string, web bool) (*Client, error) {
	if !web {
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", addr)
		if err != nil {
			return nil, err
		}
		return &Client{conn: conn, codec: tcpframe.New(conn), closeConn: sync.OnceValue(conn.Close)}, nil
	}
	sock, r, err := (&websocket.Dialer{}).DialContext(ctx, "ws://"+addr+"/gate", http.Header{"Origin": {"http://127.0.0.1"}})
	if r != nil {
		_ = r.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	conn := wsconn.NewWebSocketConn(sock)
	return &Client{conn: conn, codec: wsframe.New(conn), closeConn: sync.OnceValue(sock.Close)}, nil
}

func (c *Client) Close() error { return c.closeConn() }

func (c *Client) Detail(deadline time.Time, room, owner, created int64) (err error) {
	if !c.mu.TryLock() {
		return errors.Join(errors.New("request in flight"), c.Close())
	}
	defer c.mu.Unlock()
	defer func() {
		if err == nil || errors.Is(err, ErrWindowFull) {
			if time.Now().Before(deadline) {
				return
			}
			err = context.DeadlineExceeded
		}
		err = errors.Join(err, c.Close())
	}()
	if room <= 0 || owner <= 0 || owner == int64(c.id) || created <= 0 {
		return errors.New("invalid visitor view")
	}
	c.index++
	q := &pkt.Packet{Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_RoomDetail), Obj: 9999, RouteId: room, Index: c.index, ConnId: c.id}
	header := &pkt.Packet{Mod: q.Mod, Seq: q.Seq, Obj: room, RouteId: room, Index: c.index, ConnId: c.id}
	out := new(msg.SCRoomDetail)
	if err = c.exchange(deadline, q, &msg.CSRoomDetail{RoomId: room}, header, out); err != nil {
		return err
	}
	want := &msg.SCRoomDetail{Code: msg.SCRoomDetail_Succeeded, Room: &msg.RoomProto{Basic: &msg.RoomBasicProto{
		Id: room, RoomType: 4, Creator: &msg.UserBasicProto{Id: strconv.FormatInt(owner, 10)}, CreatedAt: created,
	}}}
	if !proto.Equal(out, want) {
		return errors.New("unexpected room detail")
	}
	return nil
}

func (c *Client) exchange(deadline time.Time, q *pkt.Packet, in proto.Message, header *pkt.Packet, out proto.Message) error {
	if !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	if err := c.conn.SetDeadline(deadline); err != nil {
		return err
	}
	data, err := proto.Marshal(in)
	if err != nil {
		return err
	}
	q.Data = data
	b, err := proto.Marshal(q)
	if err != nil {
		return err
	}
	if err = c.codec.Encode(b); err != nil {
		return err
	}
	frame, free, err := c.codec.Decode()
	if err != nil {
		return err
	}
	defer free()
	r := new(pkt.Packet)
	if err = proto.Unmarshal(frame, r); err != nil {
		return err
	}
	data = r.Data
	if r.Compress {
		data, err = compress.Decompress(data)
		if err != nil {
			return err
		}
	}
	r.Data, r.Compress = nil, false
	if !proto.Equal(r, header) {
		if windowFull(r, header, data) {
			return ErrWindowFull
		}
		return errors.New("unexpected reply header")
	}
	return proto.Unmarshal(data, out)
}

func windowFull(r, header *pkt.Packet, data []byte) bool {
	if header.Mod != int32(mod.ModuleID_Room) || header.Seq != int32(seq.RoomSeq_RoomDetail) {
		return false
	}
	want := &pkt.Packet{
		Mod: int32(mod.ModuleID_System), Seq: int32(seq.SystemSeq_ServerUnexpectedErr),
		Obj: header.Obj, ConnId: header.ConnId, Index: header.Index, RouteId: header.RouteId,
	}
	body := new(msg.SCServerUnexpectedErr)
	return proto.Equal(r, want) && proto.Unmarshal(data, body) == nil &&
		proto.Equal(body, &msg.SCServerUnexpectedErr{Mod: header.Mod, Seq: header.Seq, Msg: ErrWindowFull.Error()})
}
