package client

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	tcpframe "github.com/go-pantheon/fabrica-net/tcp/frame"
	wsframe "github.com/go-pantheon/fabrica-net/websocket/frame"
	"github.com/go-pantheon/fabrica-net/websocket/wsconn"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/security/certificate"
	"github.com/go-pantheon/fabrica-util/security/ecdh"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	mod "github.com/go-pantheon/roma/gen/api/client/module"
	pkt "github.com/go-pantheon/roma/gen/api/client/packet"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type peer struct {
	frames xnet.Codec
	key    xnet.Cryptor
	server net.Conn
	client *observedConn
}

type observedConn struct {
	net.Conn
	closes atomic.Int32
	writes atomic.Int32
}

func (c *observedConn) Close() error {
	c.closes.Add(1)
	return c.Conn.Close()
}

func (c *observedConn) Write(b []byte) (int, error) {
	c.writes.Add(1)
	return c.Conn.Write(b)
}

func (p *peer) checkClosed(t *testing.T, s *Session) {
	t.Helper()
	if p.client.closes.Load() != 1 {
		t.Fatal("failed exchange did not close the connection exactly once")
	}
	writes := p.client.writes.Load()
	if s.Heartbeat(t.Context()) == nil || p.client.writes.Load() != writes || p.client.closes.Load() != 1 {
		t.Fatal("closed session allowed further traffic or repeated close")
	}
}

func (p *peer) read(t *testing.T, body proto.Message) *pkt.Packet {
	t.Helper()
	raw, free, err := p.frames.Decode()
	check(t, err)
	defer free()
	var data []byte = raw
	if p.key != nil {
		data, err = p.key.Decrypt(data)
		check(t, err)
	}
	packet := new(pkt.Packet)
	check(t, proto.Unmarshal(data, packet))
	check(t, proto.Unmarshal(packet.Data, body))
	if packet.Obj != 0 || packet.ConnId != 0 {
		t.Fatal("client supplied identity")
	}
	return packet
}

func (p *peer) send(t *testing.T, header *pkt.Packet, body proto.Message) {
	t.Helper()
	data, err := proto.Marshal(body)
	check(t, err)
	if header.Compress {
		var buf bytes.Buffer
		w := zlib.NewWriter(&buf)
		_, err = w.Write(data)
		check(t, err)
		check(t, w.Close())
		data = buf.Bytes()
	}
	header.Data = data
	raw, err := proto.Marshal(header)
	check(t, err)
	if p.key != nil {
		raw, err = p.key.Encrypt(raw)
		check(t, err)
	}
	check(t, p.frames.Encode(raw))
}

func async(f func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- f() }()
	return done
}

type upgradeWriter struct {
	http.ResponseWriter
	conn   net.Conn
	buffer *bufio.ReadWriter
}

func (w upgradeWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, w.buffer, nil
}

func upgrade(t *testing.T, conn net.Conn, slot string) xnet.Codec {
	t.Helper()
	rw := bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))
	req, err := http.ReadRequest(rw.Reader)
	check(t, err)
	check(t, req.Body.Close())
	if req.Host != slot+":7002" || req.RequestURI != "/ws" || len(req.Header.Values("Origin")) != 1 {
		t.Fatal("wrong WebSocket endpoint or Origin count")
	}
	u := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool {
		return r.Header.Get("Origin") == "http://localhost:7002"
	}}
	sock, err := u.Upgrade(upgradeWriter{httptest.NewRecorder(), conn, rw}, req, nil)
	check(t, err)
	return wsframe.New(wsconn.NewWebSocketConn(sock))
}

func handshake(t *testing.T, gate Gate, fault string) (*Session, *peer) {
	t.Helper()
	slot, protocol := "gate-a", "tcp"
	if gate == GateB {
		slot, protocol = "gate-b", "ws"
	}
	return handshakeWith(t, slot, protocol, fault, func(a *Account, keys *Credentials, dial dialFunc) (*Session, error) {
		return connect(t.Context(), gate, a, keys, 7, dial)
	})
}

// Only the socket is substituted. No listener or DNS is needed.
func handshakeWith(t *testing.T, slot, protocol, fault string, start func(*Account, *Credentials, dialFunc) (*Session, error)) (*Session, *peer) {
	t.Helper()
	c, s := net.Pipe()
	t.Cleanup(func() { check(t, c.Close()); check(t, s.Close()) })
	check(t, s.SetDeadline(time.Now().Add(3*time.Second)))
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	check(t, err)
	server, signer, err := ed25519.GenerateKey(rand.Reader)
	check(t, err)
	var session *Session
	client := &observedConn{Conn: c}
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > time.Second || network != "tcp" || addr != slot+map[string]string{"tcp": ":7001", "ws": ":7002"}[protocol] {
			t.Error("gate target or connection budget changed")
		}
		return client, nil
	}
	account := &Account{uid: largeUID, ticket: "ticket", expires: time.Now().Unix() + 60}
	done := async(func() error {
		var connectErr error
		session, connectErr = start(account, &Credentials{client: priv, server: server}, dial)
		return connectErr
	})
	p := &peer{server: s, client: client}
	if protocol == "ws" {
		p.frames = upgrade(t, s, slot)
	} else {
		p.frames = tcpframe.New(s)
	}
	p.replyHandshake(t, pub, signer, fault)
	err = <-done
	if fault != "" {
		if !errors.Is(err, ErrMismatch) || session != nil || client.closes.Load() != 1 {
			t.Fatal("bad handshake admitted, misclassified or left open")
		}
		return nil, nil
	}
	check(t, err)
	return session, p
}

func (p *peer) replyHandshake(t *testing.T, pub ed25519.PublicKey, signer ed25519.PrivateKey, fault string) {
	t.Helper()
	in := new(msg.CSHandshake)
	h := p.read(t, in)
	now := time.Now().Unix()
	if h.Mod != int32(mod.ModuleID_System) || h.Seq != int32(seq.SystemSeq_Handshake) || h.Index != 0 || in.Token != "ticket" || in.ServerId != 7 || in.Timestamp < now-1 || !certificate.Verify(pub, in.Pub, in.Sign) {
		t.Fatal("invalid signed handshake")
	}
	sk, pk, err := ecdh.GenKeyPair()
	check(t, err)
	sig, err := certificate.Sign(signer, pk[:])
	check(t, err)
	out := &msg.SCHandshake{Sign: sig.Sign, Pub: pk[:], Timestamp: now, StartIndex: 37}
	switch fault {
	case "expired":
		out.Timestamp -= 6
	case "signature":
		out.Sign[0] ^= 1
	case "sequence":
		h.Seq++
	}
	p.send(t, &pkt.Packet{Mod: h.Mod, Seq: h.Seq}, out)
	if fault != "" {
		return
	}
	clientPub, err := ecdh.ParseKey(in.Pub)
	check(t, err)
	info, err := xnet.NewECDHInfo(sk, clientPub)
	check(t, err)
	p.key, err = xnet.NewCryptor(info.SharedKey())
	check(t, err)
}

func TestSession(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"expired", "signature", "sequence"} {
		t.Run(fault, func(t *testing.T) { t.Parallel(); handshake(t, GateA, fault) })
	}
	for _, fault := range []string{"index", "object", "route", "module", "operation", "unknown push", "other player", "plaintext"} {
		t.Run("login/"+fault, func(t *testing.T) {
			t.Parallel()
			checkLogin(t, GateA, fault)
		})
	}
	for _, tc := range []struct {
		name string
		gate Gate
	}{{"tcp", GateA}, {"ws", GateB}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkLogin(t, tc.gate, "")
		})
	}
}

func checkLogin(t *testing.T, gate Gate, fault string) {
	t.Helper()
	session, p := handshake(t, gate, "")
	checkLoginOn(t, session, p, fault)
}

func checkLoginOn(t *testing.T, session *Session, p *peer, fault string) {
	t.Helper()
	done := async(func() error { return session.Login(t.Context(), false) })
	login := new(msg.CSLogin)
	h := p.read(t, login)
	if h.Index != 37 || h.RouteId != largeUID || h.Mod != int32(mod.ModuleID_User) || h.Seq != int32(seq.UserSeq_Login) || login.Reconnect {
		t.Fatal("wrong first request")
	}
	h.Obj = largeUID
	user := &msg.UserProto{Basic: &msg.UserBasicProto{Id: encoded(t, largeUID)}}
	switch fault {
	case "index":
		h.Index++
	case "object":
		h.Obj++
	case "route":
		h.RouteId++
	case "module":
		h.Mod++
	case "operation":
		h.Seq++
	case "unknown push":
		h.Index = 0
	case "other player":
		user.Basic.Id = encoded(t, largeUID+1)
	case "plaintext":
		p.key = nil
	case "":
		p.send(t, &pkt.Packet{Mod: h.Mod, Seq: int32(seq.UserSeq_PushSyncUser), Obj: largeUID, RouteId: largeUID}, &msg.SCPushSyncUser{User: user})
	}
	h.Compress = true
	p.send(t, h, &msg.SCLogin{Code: msg.SCLogin_Succeeded, User: user})
	err := <-done
	if fault != "" {
		if !errors.Is(err, ErrMismatch) {
			t.Fatal("accepted incorrect reply")
		}
		p.checkClosed(t, session)
		return
	}
	check(t, err)
	if session.Pushes() != 1 {
		t.Fatal("push not counted")
	}
	checkHeartbeat(t, session, p, 38)
	checkRoomRoutes(t, session, p)
	if err := session.Close(); err != nil {
		t.Fatal("client close failed", err)
	}
}

func checkHeartbeat(t *testing.T, session *Session, p *peer, index int32) {
	t.Helper()
	done := async(func() error { return session.Heartbeat(t.Context()) })
	beat := new(msg.CSHeartbeat)
	h := p.read(t, beat)
	if h.Index != index || h.RouteId != largeUID || h.Mod != int32(mod.ModuleID_System) || h.Seq != int32(seq.SystemSeq_Heartbeat) || beat.ClientTime < time.Now().Unix()-1 {
		t.Fatal("heartbeat")
	}
	h.Obj = largeUID
	p.send(t, h, &msg.SCHeartbeat{Code: msg.SCHeartbeat_Succeeded, ServerTime: time.Now().Unix()})
	check(t, <-done)
}

func checkRoomRoutes(t *testing.T, session *Session, p *peer) {
	t.Helper()
	done := async(func() error {
		return session.Room(t.Context(), 0, seq.RoomSeq_RoomList, &msg.CSRoomList{}, new(msg.SCRoomList))
	})
	h := p.read(t, new(msg.CSRoomList))
	if h.Index != 39 || h.RouteId != 0 || h.Mod != int32(mod.ModuleID_Room) || h.Seq != int32(seq.RoomSeq_RoomList) {
		t.Fatal("list route")
	}
	p.send(t, &pkt.Packet{Mod: h.Mod, Seq: h.Seq, Index: h.Index, RouteId: 0, Obj: 1}, &msg.SCRoomList{Code: msg.SCRoomList_Succeeded})
	check(t, <-done)
	done = async(func() error {
		return session.Room(t.Context(), math.MaxInt64, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{RoomId: math.MaxInt64}, new(msg.SCRoomDetail))
	})
	detail := new(msg.CSRoomDetail)
	h = p.read(t, detail)
	if h.Index != 40 || h.Mod != int32(mod.ModuleID_Room) || h.Seq != int32(seq.RoomSeq_RoomDetail) || h.RouteId != math.MaxInt64 || detail.RoomId != math.MaxInt64 {
		t.Fatal("room ID changed in transit")
	}
	h.Obj = math.MaxInt64
	p.send(t, h, &msg.SCRoomDetail{Code: msg.SCRoomDetail_ErrRoomNotFound})
	check(t, <-done)
}

func TestRoomReplyIdentity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		room, route, obj int64
		want             error
	}{
		{"list", 0, 0, 1, nil},
		{"echoed list object", 0, 0, 0, ErrMismatch},
		{"foreign list object", 0, 0, 2, ErrMismatch},
		{"internal list route", 0, 1, 1, ErrMismatch},
		{"room one", 1, 1, 1, nil},
		{"list instead of room one", 1, 0, 1, ErrMismatch},
		{"foreign room object", 72, 72, 1, ErrMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, p := handshake(t, GateA, "")
			op := seq.RoomSeq_RoomDetail
			var in, out proto.Message = &msg.CSRoomDetail{RoomId: tc.room}, new(msg.SCRoomDetail)
			if tc.room == 0 {
				op, in, out = seq.RoomSeq_RoomList, new(msg.CSRoomList), new(msg.SCRoomList)
			}
			done := async(func() error { return s.Room(t.Context(), tc.room, op, in, out) })
			q := p.read(t, proto.Clone(in))
			if q.RouteId != tc.room || q.Mod != int32(mod.ModuleID_Room) || q.Seq != int32(op) {
				t.Fatal("wrong outgoing request")
			}
			p.send(t, &pkt.Packet{Mod: q.Mod, Seq: q.Seq, Index: q.Index, RouteId: tc.route, Obj: tc.obj}, proto.Clone(out))
			if err := <-done; !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if tc.want != nil {
				p.checkClosed(t, s)
			}
		})
	}
}

func TestServerError(t *testing.T) {
	t.Parallel()
	const (
		detail = seq.RoomSeq_RoomDetail
		create = seq.RoomSeq_CreateRoom
		list   = seq.RoomSeq_RoomList
		busy   = "room_read_busy"
		full   = "room_command_window_full"
	)
	for _, tc := range []struct {
		name   string
		op     seq.RoomSeq
		reason string
		mutate func(*pkt.Packet, *msg.SCServerUnexpectedErr)
		want   error
	}{
		{"busy", detail, busy, nil, ErrRoomReadBusy},
		{"read window", detail, "room_read_window_full", nil, ErrRoomReadWindowFull},
		{"command window", create, full, nil, ErrRoomCommandWindowFull},
		{"legacy detail", detail, full, nil, ErrRoomCommandWindowFull},
		{"unconfirmed write", create, "", nil, ErrOutcomeUnknown},
		{"private reason", create, "PRIVATE-RESPONSE", nil, ErrOutcomeUnknown},
		{"read reason on write", create, busy, nil, ErrOutcomeUnknown},
		{"read window on write", create, "room_read_window_full", nil, ErrOutcomeUnknown},
		{"near match", detail, busy + " ", nil, ErrOutcomeUnknown},
		{"list system error", list, "", nil, ErrOutcomeUnknown},
		{"list is not a command window", list, full, nil, ErrOutcomeUnknown},
		{"list route on system error", list, "", func(h *pkt.Packet, _ *msg.SCServerUnexpectedErr) { h.RouteId = 0 }, ErrMismatch},
		{"wrong index", detail, busy, func(h *pkt.Packet, _ *msg.SCServerUnexpectedErr) { h.Index++ }, ErrMismatch},
		{"zero index", detail, busy, func(h *pkt.Packet, _ *msg.SCServerUnexpectedErr) { h.Index = 0 }, ErrMismatch},
		{"wrong connection", detail, busy, func(h *pkt.Packet, _ *msg.SCServerUnexpectedErr) { h.ConnId++ }, ErrMismatch},
		{"wrong route", detail, busy, func(h *pkt.Packet, _ *msg.SCServerUnexpectedErr) { h.RouteId++ }, ErrMismatch},
		{"wrong object", detail, busy, func(h *pkt.Packet, _ *msg.SCServerUnexpectedErr) { h.Obj++ }, ErrMismatch},
		{"wrong original module", detail, busy, func(_ *pkt.Packet, b *msg.SCServerUnexpectedErr) { b.Mod++ }, ErrMismatch},
		{"wrong original operation", detail, busy, func(_ *pkt.Packet, b *msg.SCServerUnexpectedErr) { b.Seq++ }, ErrMismatch},
		{"other system message", detail, busy, func(h *pkt.Packet, _ *msg.SCServerUnexpectedErr) { h.Seq++ }, ErrMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, p := handshake(t, GateA, "")
			var route, obj int64 = 72, 72
			var in, out proto.Message = &msg.CSRoomDetail{RoomId: route}, new(msg.SCRoomDetail)
			switch tc.op {
			case create:
				in, out = &msg.CSCreateRoom{RoomType: 4}, new(msg.SCCreateRoom)
			case list:
				route, obj = 0, 1
				in, out = new(msg.CSRoomList), new(msg.SCRoomList)
			}
			done := async(func() error { return s.Room(t.Context(), route, tc.op, in, out) })
			q := p.read(t, proto.Clone(in))
			header := &pkt.Packet{Mod: int32(mod.ModuleID_System), Seq: int32(seq.SystemSeq_ServerUnexpectedErr), Index: q.Index, RouteId: obj, Obj: obj, Compress: true}
			body := &msg.SCServerUnexpectedErr{Mod: q.Mod, Seq: q.Seq, Msg: tc.reason}
			if tc.mutate != nil {
				tc.mutate(header, body)
			}
			p.send(t, header, body)
			err := <-done
			if err == nil || strings.Contains(err.Error(), "PRIVATE-RESPONSE") || s.Pushes() != 0 {
				t.Fatal("system error lost, leaked or counted as push")
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if errors.Is(tc.want, ErrRejected) {
				if !errors.Is(err, ErrRejected) || p.client.closes.Load() != 0 {
					t.Fatal("correlated rejection misclassified or closed the session")
				}
				checkHeartbeat(t, s, p, 38)
				check(t, s.Close())
			} else {
				if errors.Is(err, ErrRejected) {
					t.Fatal("unconfirmed response counted as a refusal")
				}
				p.checkClosed(t, s)
			}
		})
	}
}

func TestPlayerServerError(t *testing.T) {
	t.Parallel()
	s, p := handshake(t, GateB, "")
	done := async(func() error { return s.Heartbeat(t.Context()) })
	q := p.read(t, new(msg.CSHeartbeat))
	// Heartbeat and RoomDetail share a sequence number. The module must also match.
	p.send(t, &pkt.Packet{
		Mod: int32(mod.ModuleID_System), Seq: int32(seq.SystemSeq_ServerUnexpectedErr),
		Index: q.Index, RouteId: largeUID, Obj: largeUID,
	}, &msg.SCServerUnexpectedErr{Mod: q.Mod, Seq: q.Seq, Msg: "room_read_busy"})
	if err := <-done; !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatal("player failure classified as a room rejection")
	}
	p.checkClosed(t, s)
}

func TestPlayerFailureClosesSession(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		want error
	}{
		{"login rejected", ErrRejected},
		{"heartbeat rejected", ErrRejected},
		{"stale heartbeat", ErrMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, p := handshake(t, GateB, "")
			var done <-chan error
			if tc.name == "login rejected" {
				done = async(func() error { return s.Login(t.Context(), false) })
				q := p.read(t, new(msg.CSLogin))
				q.Obj = largeUID
				p.send(t, q, &msg.SCLogin{Code: msg.SCLogin_ErrAccountBanned})
			} else {
				done = async(func() error { return s.Heartbeat(t.Context()) })
				q := p.read(t, new(msg.CSHeartbeat))
				q.Obj = largeUID
				body := &msg.SCHeartbeat{Code: msg.SCHeartbeat_ErrTime, ServerTime: time.Now().Unix()}
				if tc.name == "stale heartbeat" {
					body.Code = msg.SCHeartbeat_Succeeded
					body.ServerTime -= 60
				}
				p.send(t, q, body)
			}
			if !errors.Is(<-done, tc.want) {
				t.Fatal("misclassified player failure")
			}
			p.checkClosed(t, s)
		})
	}
}

func TestRoomInterrupted(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		want error
	}{
		{"disconnect", ErrTransport},
		{"cancel", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, p := handshake(t, GateA, "")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := async(func() error {
				return s.Room(ctx, 72, seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: 4}, new(msg.SCCreateRoom))
			})
			q := p.read(t, new(msg.CSCreateRoom))
			if q.Index != 37 || q.RouteId != 72 {
				t.Fatal("wrong create request")
			}
			writes := p.client.writes.Load()
			if tc.name == "disconnect" {
				check(t, p.server.Close())
			} else {
				cancel()
			}
			err := <-done
			if !errors.Is(err, tc.want) || errors.Is(err, ErrRejected) || p.client.writes.Load() != writes {
				t.Fatal("interrupted request retried or misclassified")
			}
			p.checkClosed(t, s)
		})
	}
}

func TestInvalidCommandCannotConfirmRejection(t *testing.T) {
	t.Parallel()
	for _, op := range []seq.RoomSeq{seq.RoomSeq_RoomUnspecified, seq.RoomSeq_PushJoinedRoom, 9000} {
		q := &pkt.Packet{Index: 37, RouteId: 72, Mod: int32(mod.ModuleID_Room), Seq: int32(op)}
		for _, reason := range []string{"room_command_window_full", "gateway draining"} {
			data, err := proto.Marshal(&msg.SCServerUnexpectedErr{Mod: q.Mod, Seq: q.Seq, Msg: reason})
			check(t, err)
			if !errors.Is(serverError(q, data), ErrOutcomeUnknown) {
				t.Fatal("non-command accepted as a confirmed rejection")
			}
		}
	}
}

func TestWebSocketRoomRecovery(t *testing.T) {
	t.Parallel()
	s, p := handshake(t, GateB, "")
	for i, reason := range []string{"room_read_window_full", "room_read_busy", ""} {
		out := new(msg.SCRoomDetail)
		done := async(func() error {
			return s.Room(t.Context(), 72, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{RoomId: 72}, out)
		})
		q := p.read(t, new(msg.CSRoomDetail))
		if q.Index != 37+int32(i) || q.RouteId != 72 || q.Seq != int32(seq.RoomSeq_RoomDetail) {
			t.Fatal("reused an index or changed request after a refusal")
		}
		q.Obj = q.RouteId
		if reason != "" {
			body := &msg.SCServerUnexpectedErr{Mod: q.Mod, Seq: q.Seq, Msg: reason}
			q.Mod, q.Seq = int32(mod.ModuleID_System), int32(seq.SystemSeq_ServerUnexpectedErr)
			p.send(t, q, body)
			if !errors.Is(<-done, ErrRejected) || p.client.closes.Load() != 0 {
				t.Fatal("confirmed room refusal did not preserve the existing session")
			}
			continue
		}
		p.send(t, q, &msg.SCRoomDetail{Code: msg.SCRoomDetail_Succeeded, Room: &msg.RoomProto{Basic: &msg.RoomBasicProto{Id: 72}}})
		check(t, <-done)
		if out.Code != msg.SCRoomDetail_Succeeded || out.Room.GetBasic().GetId() != 72 {
			t.Fatal("missing detail on the original connection after recovery")
		}
	}
	check(t, s.Close())
}

func TestRoomDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s, p := handshake(t, GateB, "")
		done := async(func() error {
			return s.Room(t.Context(), 72, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{RoomId: 72}, new(msg.SCRoomDetail))
		})
		p.read(t, new(msg.CSRoomDetail))
		writes := p.client.writes.Load()
		err := <-done
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrRejected) || p.client.writes.Load() != writes {
			t.Fatal("timeout retried or misclassified")
		}
		p.checkClosed(t, s)
	})
}

type delayedDecode struct {
	xnet.Codec
	delay time.Duration
}

func (d delayedDecode) Decode() (xnet.Pack, func(), error) {
	frame, free, err := d.Codec.Decode()
	time.Sleep(d.delay)
	return frame, free, err
}

func TestIdleLossAndLateDecode(t *testing.T) {
	t.Parallel()
	for _, gate := range []Gate{GateA, GateB} {
		for _, mode := range []string{"idle", "correct", "wrong", "duplicate", "cancel"} {
			synctest.Test(t, func(t *testing.T) {
				s, p := handshake(t, gate, "")
				checkHeartbeat(t, s, p, s.next)
				if mode == "idle" {
					check(t, p.server.Close())
					if s.Heartbeat(t.Context()) == nil {
						t.Fatal("dead idle connection confirmed")
					}
					return
				}
				s.frames = delayedDecode{s.frames, time.Second + time.Millisecond}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := async(func() error { return s.MeasuredHeartbeat(ctx) })
				h := p.read(t, new(msg.CSHeartbeat))
				h.Obj = largeUID
				var want error
				switch mode {
				case "wrong":
					h.Obj++
					want = ErrMismatch
				case "duplicate":
					h.Index--
					want = ErrDuplicate
				}
				p.send(t, h, &msg.SCHeartbeat{Code: msg.SCHeartbeat_Succeeded, ServerTime: time.Now().Unix()})
				if mode == "cancel" {
					synctest.Wait()
					cancel()
					want = context.Canceled
				}
				if got := <-done; !errors.Is(got, want) {
					t.Fatalf("late %s masked: %v", mode, got)
				}
			})
		}
	}
}

func TestStrictLateReply(t *testing.T) {
	t.Parallel()
	for _, gate := range []Gate{GateA, GateB} {
		for _, op := range []string{"login", "heartbeat", "create", "seed-detail"} {
			synctest.Test(t, func(t *testing.T) {
				s, p := handshake(t, gate, "")
				s.frames = delayedDecode{s.frames, 1001 * time.Millisecond}
				var req, reply proto.Message
				var send func() error
				switch op {
				case "login":
					req = new(msg.CSLogin)
					reply = &msg.SCLogin{Code: msg.SCLogin_Succeeded, User: &msg.UserProto{Basic: &msg.UserBasicProto{Id: encoded(t, largeUID)}}}
					send = func() error { return s.Login(t.Context(), false) }
				case "heartbeat":
					req = new(msg.CSHeartbeat)
					reply = &msg.SCHeartbeat{Code: msg.SCHeartbeat_Succeeded, ServerTime: time.Now().Unix()}
					send = func() error { return s.Heartbeat(t.Context()) }
				case "create":
					req = new(msg.CSCreateRoom)
					reply = &msg.SCCreateRoom{Code: msg.SCCreateRoom_Succeeded}
					send = func() error {
						return s.Room(t.Context(), 72, seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: 4}, new(msg.SCCreateRoom))
					}
				case "seed-detail":
					req = new(msg.CSRoomDetail)
					reply = &msg.SCRoomDetail{Code: msg.SCRoomDetail_Succeeded}
					send = func() error {
						return s.Room(t.Context(), 72, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{RoomId: 72}, new(msg.SCRoomDetail))
					}
				}
				done := async(send)
				q := p.read(t, req)
				q.Obj = q.RouteId
				writes := p.client.writes.Load()
				p.send(t, q, reply)
				if !errors.Is(<-done, context.DeadlineExceeded) || p.client.writes.Load() != writes {
					t.Fatalf("late %s accepted or replayed", op)
				}
				p.checkClosed(t, s)
			})
		}
	}
}

func TestMeasuredDetailScope(t *testing.T) {
	t.Parallel()
	for _, gate := range []Gate{GateA, GateB} {
		for _, mode := range []string{"exact", "late", "cancel", "wrong", "duplicate", "disconnect"} {
			synctest.Test(t, func(t *testing.T) {
				checkMeasuredDetail(t, gate, mode)
			})
		}
	}
}

func checkMeasuredDetail(t *testing.T, gate Gate, mode string) {
	t.Helper()
	s, p := handshake(t, gate, "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	delay := 1001 * time.Millisecond
	switch mode {
	case "disconnect":
		delay = 0
	case "exact":
		delay = time.Second
	}
	s.frames = delayedDecode{s.frames, delay}
	out := new(msg.SCRoomDetail)
	done := async(func() error { return s.MeasuredRoomDetail(ctx, 72, out) })
	req := new(msg.CSRoomDetail)
	q := p.read(t, req)
	if q.RouteId != 72 || req.RoomId != 72 || q.Seq != int32(seq.RoomSeq_RoomDetail) || q.Mod != int32(mod.ModuleID_Room) {
		t.Fatal("wrong measured operation")
	}
	q.Obj = 72
	writes := p.client.writes.Load()
	var want error
	switch mode {
	case "wrong":
		q.Obj++
		want = ErrMismatch
	case "duplicate":
		q.Index--
		want = ErrDuplicate
	case "disconnect":
		check(t, p.server.Close())
		want = ErrTransport
	}
	if mode != "disconnect" {
		p.send(t, q, &msg.SCRoomDetail{Code: msg.SCRoomDetail_Succeeded})
	}
	if mode == "cancel" {
		synctest.Wait()
		cancel()
		want = context.Canceled
	}
	if got := <-done; !errors.Is(got, want) || p.client.writes.Load() != writes {
		t.Fatalf("measured %s changed or replayed: %v", mode, got)
	}
	if want != nil {
		p.checkClosed(t, s)
		return
	}
	if out.Code != msg.SCRoomDetail_Succeeded {
		t.Fatal("lost measured reply")
	}
	// The preceding measured call cannot relax the next ordinary heartbeat.
	done = async(func() error { return s.Heartbeat(t.Context()) })
	h := p.read(t, new(msg.CSHeartbeat))
	h.Obj = largeUID
	p.send(t, h, &msg.SCHeartbeat{Code: msg.SCHeartbeat_Succeeded, ServerTime: time.Now().Unix()})
	if !errors.Is(<-done, context.DeadlineExceeded) {
		t.Fatal("measurement leaked into ordinary request")
	}
	p.checkClosed(t, s)
}
