package client

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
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

func upgrade(t *testing.T, conn net.Conn) xnet.Codec {
	t.Helper()
	rw := bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))
	req, err := http.ReadRequest(rw.Reader)
	check(t, err)
	check(t, req.Body.Close())
	if req.Host != "gate-b:7002" || req.RequestURI != "/ws" || len(req.Header.Values("Origin")) != 1 {
		t.Fatal("wrong WebSocket endpoint or Origin count")
	}
	u := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool {
		return r.Header.Get("Origin") == "http://localhost:7002"
	}}
	sock, err := u.Upgrade(upgradeWriter{httptest.NewRecorder(), conn, rw}, req, nil)
	check(t, err)
	return wsframe.New(wsconn.NewWebSocketConn(sock))
}

// Only the socket is substituted. Neither gateway uses a listener or DNS.
func handshake(t *testing.T, gate Gate, fault string) (*Session, *peer) {
	t.Helper()
	c, s := net.Pipe()
	t.Cleanup(func() { check(t, c.Close()); check(t, s.Close()) })
	check(t, s.SetDeadline(time.Now().Add(3*time.Second)))
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	check(t, err)
	server, signer, err := ed25519.GenerateKey(rand.Reader)
	check(t, err)
	var session *Session
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > time.Second || network != "tcp" || addr != map[Gate]string{GateA: "gate-a:7001", GateB: "gate-b:7002"}[gate] {
			t.Error("gate target or connection budget changed")
		}
		return c, nil
	}
	account := &Account{uid: largeUID, ticket: "ticket", expires: time.Now().Unix() + 60}
	done := async(func() error {
		var connectErr error
		session, connectErr = connect(t.Context(), gate, account, &Credentials{client: priv, server: server}, 7, dial)
		return connectErr
	})
	p := new(peer)
	if gate == GateB {
		p.frames = upgrade(t, s)
	} else {
		p.frames = tcpframe.New(s)
	}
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
	err = <-done
	if fault != "" {
		if err == nil {
			t.Fatal("bad handshake admitted")
		}
		return nil, nil
	}
	check(t, err)
	clientPub, err := ecdh.ParseKey(in.Pub)
	check(t, err)
	info, err := xnet.NewECDHInfo(sk, clientPub)
	check(t, err)
	p.key, err = xnet.NewCryptor(info.SharedKey())
	check(t, err)
	return session, p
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
		if err == nil {
			t.Fatal("accepted incorrect reply")
		}
		return
	}
	check(t, err)
	if session.Pushes() != 1 {
		t.Fatal("push not counted")
	}
	checkHeartbeat(t, session, p)
	checkRoomRoutes(t, session, p)
	if err := session.Close(); err != nil {
		t.Fatal("client close failed", err)
	}
}

func checkHeartbeat(t *testing.T, session *Session, p *peer) {
	t.Helper()
	done := async(func() error { return session.Heartbeat(t.Context()) })
	beat := new(msg.CSHeartbeat)
	h := p.read(t, beat)
	if h.Index != 38 || h.RouteId != largeUID || h.Mod != int32(mod.ModuleID_System) || h.Seq != int32(seq.SystemSeq_Heartbeat) || beat.ClientTime < time.Now().Unix()-1 {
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
	p.send(t, h, &msg.SCRoomList{Code: msg.SCRoomList_Succeeded})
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
