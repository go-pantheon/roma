package client

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	tcpframe "github.com/go-pantheon/fabrica-net/tcp/frame"
	wsframe "github.com/go-pantheon/fabrica-net/websocket/frame"
	"github.com/go-pantheon/fabrica-net/websocket/wsconn"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/security/certificate"
	"github.com/go-pantheon/fabrica-util/security/ecdh"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	mod "github.com/go-pantheon/roma/gen/api/client/module"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/gorilla/websocket"
)

type Gate int

const (
	GateA Gate = iota
	GateB
)

type Credentials struct {
	client ed25519.PrivateKey
	server ed25519.PublicKey
}

func LoadCredentials() (*Credentials, error) {
	return LoadCredentialsFrom("/client/client.key", "/client/server.crt")
}

// LoadCredentialsFrom reads the client signing key and pinned server certificate.
func LoadCredentialsFrom(keyPath, certPath string) (*Credentials, error) {
	key, err := os.ReadFile(filepath.Clean(keyPath))
	if err != nil {
		return nil, errors.New("client key unavailable")
	}
	defer clear(key)
	crt, err := os.ReadFile(filepath.Clean(certPath))
	if err != nil {
		return nil, errors.New("server certificate unavailable")
	}
	return credentials(key, crt)
}

func credentials(key, crt []byte) (*Credentials, error) {
	priv, err := certificate.ImportPriFromPEM(key)
	if err != nil || len(priv) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid client key")
	}
	cert, err := certificate.ImportCertFromPEM(crt)
	if err != nil || certificate.VerifyCert(cert) != nil {
		return nil, errors.New("invalid server certificate")
	}
	pub, err := certificate.ExportPubFromCert(cert)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return nil, errors.New("invalid server key")
	}
	return &Credentials{client: priv, server: pub}, nil
}

func Connect(ctx context.Context, gate Gate, a *Account, keys *Credentials, serverID int64) (*Session, error) {
	return connect(ctx, gate, a, keys, serverID, (&net.Dialer{}).DialContext)
}

// ConnectTCP opens one encrypted session to a configured development gateway.
func ConnectTCP(ctx context.Context, address string, a *Account, keys *Credentials, serverID int64) (*Session, error) {
	if !ValidGateTCP(address) {
		return nil, ErrMismatch
	}
	return openEndpoint(ctx, address, "tcp", a, keys, serverID, (&net.Dialer{}).DialContext, false)
}

type dialFunc func(context.Context, string, string) (net.Conn, error)

func connect(ctx context.Context, gate Gate, a *Account, keys *Credentials, serverID int64, dial dialFunc) (*Session, error) {
	switch gate {
	case GateA:
		return connectTo(ctx, "gate-a", "tcp", a, keys, serverID, dial)
	case GateB:
		return connectTo(ctx, "gate-b", "ws", a, keys, serverID, dial)
	default:
		return nil, ErrMismatch
	}
}

// ConnectTo opens one encrypted session to gate-a through gate-d over tcp or ws.
func ConnectTo(ctx context.Context, slot, protocol string, a *Account, keys *Credentials, serverID int64) (*Session, error) {
	return connectTo(ctx, slot, protocol, a, keys, serverID, (&net.Dialer{}).DialContext)
}

// ConnectObserved captures the actual transport endpoint for the private G1 driver.
func ConnectObserved(ctx context.Context, slot, protocol string, a *Account, keys *Credentials, serverID int64) (*Session, error) {
	return openSession(ctx, slot, protocol, a, keys, serverID, (&net.Dialer{}).DialContext, true)
}

func connectTo(ctx context.Context, slot, protocol string, a *Account, keys *Credentials, serverID int64, dial dialFunc) (*Session, error) {
	return openSession(ctx, slot, protocol, a, keys, serverID, dial, false)
}

func openSession(ctx context.Context, slot, protocol string, a *Account, keys *Credentials, serverID int64, dial dialFunc, observe bool) (*Session, error) {
	switch slot {
	case "gate-a", "gate-b", "gate-c", "gate-d":
	default:
		return nil, ErrMismatch
	}
	address := slot + ":7001"
	if protocol == "ws" {
		address = slot + ":7002"
	}
	return openEndpoint(ctx, address, protocol, a, keys, serverID, dial, observe)
}

func openEndpoint(ctx context.Context, address, protocol string, a *Account, keys *Credentials, serverID int64, dial dialFunc, observe bool) (*Session, error) {
	if a == nil || a.uid <= 0 || a.ticket == "" || a.expires <= time.Now().Unix() || keys == nil || serverID <= 0 {
		return nil, ErrMismatch
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var s *Session
	switch protocol {
	case "tcp":
		conn, err := dial(ctx, "tcp", address)
		if err != nil {
			return nil, ErrTransport
		}
		s = newSession(a.uid, tcpframe.New(conn), conn.SetDeadline, conn.Close)
		if observe {
			s.peer, s.protocol = conn.RemoteAddr().String(), "tcp"
		}
	case "ws":
		ws := websocket.Dialer{NetDialContext: dial}
		sock, resp, err := ws.DialContext(ctx, "ws://"+address+"/ws", http.Header{"Origin": {"http://localhost:7002"}})
		if resp != nil {
			_ = resp.Body.Close()
		}
		if err != nil {
			return nil, upgradeError(ctx, resp, err)
		}
		sock.SetReadLimit(4 << 20)
		frames := wsframe.New(wsconn.NewWebSocketConn(sock))
		deadline := func(t time.Time) error { return errors.Join(sock.SetReadDeadline(t), sock.SetWriteDeadline(t)) }
		// Cancellation must unblock I/O even when the peer has stopped reading.
		s = newSession(a.uid, frames, deadline, sock.Close)
		if observe {
			s.peer, s.protocol = sock.RemoteAddr().String(), "ws"
		}
	default:
		return nil, ErrMismatch
	}
	if err := s.handshake(ctx, keys, a.ticket, serverID); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	if observe {
		var token [16]byte
		if _, err := rand.Read(token[:]); err != nil || token == [16]byte{} {
			return nil, errors.Join(ErrTransport, s.Close())
		}
		s.connection = hex.EncodeToString(token[:])
	}
	return s, nil
}

func upgradeError(ctx context.Context, resp *http.Response, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return context.DeadlineExceeded
	}
	if resp != nil {
		switch resp.StatusCode {
		case http.StatusForbidden:
			return ErrRejected
		case http.StatusSwitchingProtocols:
			// Gorilla received 101 but rejected the upgrade headers.
			return ErrMismatch
		}
	}
	return ErrTransport
}

func (s *Session) handshake(ctx context.Context, keys *Credentials, ticket string, serverID int64) error {
	private, pub, err := ecdh.GenKeyPair()
	if err != nil {
		return ErrTransport
	}
	signature, err := certificate.Sign(keys.client, pub[:])
	if err != nil {
		return ErrTransport
	}
	in := &msg.CSHandshake{Token: ticket, ServerId: serverID, Pub: pub[:], Sign: signature.Sign, Timestamp: time.Now().Unix()}
	out := new(msg.SCHandshake)
	if err = s.exchange(ctx, mod.ModuleID_System, int32(seq.SystemSeq_Handshake), 0, in, out); err != nil {
		return err
	}
	if !nearNow(out.Timestamp) || out.StartIndex <= 0 || !certificate.Verify(keys.server, out.Pub, out.Sign) {
		return ErrMismatch
	}
	server, err := ecdh.ParseKey(out.Pub)
	if err != nil {
		return ErrMismatch
	}
	info, err := xnet.NewECDHInfo(private, server)
	if err != nil {
		return ErrMismatch
	}
	s.key, err = xnet.NewCryptor(info.SharedKey())
	if err != nil {
		return ErrTransport
	}
	s.next = out.StartIndex
	return nil
}
