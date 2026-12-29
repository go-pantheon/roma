package client

import (
	"context"
	"crypto/x509/pkix"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tcpframe "github.com/go-pantheon/fabrica-net/tcp/frame"
	"github.com/go-pantheon/fabrica-util/security/certificate"
	account "github.com/go-pantheon/roma/gen/api/server/account/interface/account/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestAccountTransport(t *testing.T) {
	t.Parallel()
	// Requests to loopback bypass environment proxies even on the default transport.
	if newAccountTransport().Proxy != nil {
		t.Fatal("account transport must dial the configured origin directly")
	}
}

func TestLoginOrigin(t *testing.T) {
	t.Parallel()
	for _, origin := range []string{"https://accounts.example", "https://accounts.example:8443", "http://127.0.0.2", "http://[::1]:8100"} {
		if !ValidAccountURL(origin) {
			t.Error("valid account origin rejected")
		}
	}
	for _, origin := range []string{
		"", "https://", "https://:443", "https://host:", "https://host:0", "https://host:65536",
		"ftp://127.0.0.1", "http://account:8100", "http://localhost", "http://127.0.0.1.example",
		"http://0.0.0.0", "http://[::]", "http://::1:80", "https://user:pass@host", "https://@host",
		"https://host/", "https://host/path", "https://host?", "https://host?a=1", "https://host#", "https://host#frag",
	} {
		if ValidAccountURL(origin) {
			t.Error("unsafe account origin accepted")
		}
	}
}

func TestLoginPreflight(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer srv.Close()
	for _, tc := range []struct{ origin, color, user, password string }{
		{srv.URL + "#" + marker, "blue", "owner", marker},
		{srv.URL + "?", "blue", "owner", marker},
		{srv.URL, "", "owner", marker},
		{srv.URL, "blue", "", marker},
		{srv.URL, "blue", "owner", ""},
	} {
		a, err := Login(t.Context(), tc.origin, tc.color, tc.user, tc.password)
		if a != nil || !errors.Is(err, ErrMismatch) || strings.Contains(err.Error(), marker) {
			t.Fatal("invalid login input accepted or exposed")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if a, err := Login(ctx, srv.URL, "blue", "owner", marker); a != nil || !errors.Is(err, context.Canceled) || calls.Load() != 0 {
		t.Fatal("invalid or canceled login reached account service")
	}
}

func loginHandler(t *testing.T, calls *atomic.Int32, status int, wire []byte) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		var in account.UsernameLoginRequest
		body, err := io.ReadAll(r.Body)
		if calls.Add(1) != 1 || r.Method != http.MethodPost || r.RequestURI != "/accounts/v1/username/login" ||
			err != nil || protojson.Unmarshal(body, &in) != nil || in.Color != "blue" || in.Username != marker+"-u" || in.Password != marker+"-p" {
			t.Error("unexpected account request")
			return
		}
		if status == http.StatusTemporaryRedirect {
			w.Header().Set("Location", "/"+marker)
		}
		w.WriteHeader(status)
		if _, err := w.Write(wire); err != nil {
			t.Error("writing login reply")
		}
	}
}

func TestLogin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		change func(*account.LoginInfo)
		want   error
	}{
		{"existing", 200, nil, nil},
		{"rejected", 401, nil, ErrRejected},
		{"redirect", 307, nil, ErrTransport},
		{"missing info", 200, nil, ErrMismatch},
		{"malformed", 200, nil, ErrMismatch},
		{"invalid id", 200, func(i *account.LoginInfo) { i.AccountId = "-1" }, ErrMismatch},
		{"new account", 200, func(i *account.LoginInfo) { i.Register = true }, ErrMismatch},
		{"missing token", 200, func(i *account.LoginInfo) { i.Token = "" }, ErrMismatch},
		{"expired token", 200, func(i *account.LoginInfo) { i.TokenTimeout = 1 }, ErrMismatch},
		{"missing session", 200, func(i *account.LoginInfo) { i.Session = "" }, ErrMismatch},
		{"expired session", 200, func(i *account.LoginInfo) { i.SessionTimeout = 1 }, ErrMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			until := time.Now().Add(time.Minute).Unix()
			info := &account.LoginInfo{AccountId: encoded(t, largeUID), Session: marker + "-s", Token: marker + "-t", TokenTimeout: until, SessionTimeout: until + 60}
			if tc.change != nil {
				tc.change(info)
			}
			if tc.name == "missing info" {
				info = nil
			}
			wire, err := protojson.Marshal(&account.UsernameLoginResponse{Info: info})
			check(t, err)
			if tc.name == "malformed" || tc.status != 200 {
				wire = []byte(marker)
			}
			var calls atomic.Int32
			srv := httptest.NewServer(loginHandler(t, &calls, tc.status, wire))
			defer srv.Close()
			a, err := Login(t.Context(), srv.URL, "blue", marker+"-u", marker+"-p")
			if calls.Load() != 1 || !errors.Is(err, tc.want) {
				t.Fatal("wrong request count or login result")
			}
			if err == nil {
				if a == nil || a.UID() != largeUID || a.ticket != marker+"-t" || a.expires != until {
					t.Fatal("login did not retain the exact UID and login ticket")
				}
				return
			}
			failure, ok := errors.AsType[*AccountError](err)
			if a != nil || !ok || failure.Step != "login" || strings.Contains(err.Error(), marker) || strings.Contains(failure.Err.Error(), marker) {
				t.Fatal("login failure lost its stage or exposed private data")
			}
		})
	}
}

func TestLoadCredentialsFrom(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pair, err := certificate.GenKeyPair()
	check(t, err)
	key, err := certificate.ExportPriToPEM(pair.Pri)
	check(t, err)
	cert, err := certificate.CreateSelfSignedCert(pkix.Name{}, 1)
	check(t, err)
	expired, err := certificate.CreateSelfSignedCert(pkix.Name{}, -1)
	check(t, err)
	write := func(name string, data []byte) string {
		path := filepath.Join(dir, marker+name)
		check(t, os.WriteFile(path, data, 0600))
		return path
	}
	k, c := write(".key", key), write(".crt", cert.CertPEM)
	keys, err := LoadCredentialsFrom(k, c)
	check(t, err)
	if !keys.client.Equal(pair.Pri) || !keys.server.Equal(cert.KeyPair.Pub) {
		t.Fatal("loaded wrong key pair")
	}
	bad, missing := write(".bad", []byte(marker)), filepath.Join(dir, marker)
	for _, paths := range [][2]string{{missing, c}, {k, missing}, {bad, c}, {k, bad}, {k, write(".expired", expired.CertPEM)}} {
		if keys, err := LoadCredentialsFrom(paths[0], paths[1]); keys != nil || err == nil || strings.Contains(err.Error(), marker) {
			t.Fatal("invalid credentials accepted or exposed")
		}
	}
}

func TestConnectTCP(t *testing.T) {
	t.Parallel()
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	check(t, err)
	defer func() { check(t, ln.Close()) }()
	check(t, ln.SetDeadline(time.Now().Add(3*time.Second)))
	pair, err := certificate.GenKeyPair()
	check(t, err)
	server, err := certificate.GenKeyPair()
	check(t, err)
	keys := &Credentials{client: pair.Pri, server: server.Pub}
	a := &Account{uid: largeUID, ticket: "ticket", expires: 1}
	addr := ln.Addr().String()
	if s, err := ConnectTCP(t.Context(), addr, a, keys, 7); s != nil || !errors.Is(err, ErrMismatch) {
		t.Fatal("expired login ticket accepted")
	}
	a.expires = time.Now().Unix() + 60
	for _, address := range []string{"", ":7001", marker, marker + ":0", marker + ":65536", "127.0.0.1:http"} {
		if s, err := ConnectTCP(t.Context(), address, a, keys, 7); s != nil || !errors.Is(err, ErrMismatch) || strings.Contains(err.Error(), marker) {
			t.Fatal("invalid TCP address accepted or exposed")
		}
	}
	if s, err := ConnectTCP(t.Context(), addr, a, keys, 0); s != nil || !errors.Is(err, ErrMismatch) {
		t.Fatal("invalid server ID accepted")
	}
	var s *Session
	done := async(func() error {
		var err error
		s, err = ConnectTCP(t.Context(), addr, a, keys, 7)
		return err
	})
	conn, err := ln.Accept()
	check(t, err)
	defer func() { check(t, conn.Close()) }()
	check(t, conn.SetDeadline(time.Now().Add(3*time.Second)))
	p := &peer{server: conn, frames: tcpframe.New(conn)}
	p.replyHandshake(t, pair.Pub, server.Pri, "")
	check(t, <-done)
	checkLoginOn(t, s, p, "")
}
