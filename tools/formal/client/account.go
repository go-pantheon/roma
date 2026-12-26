// Package client connects to the fixed P10 account and gate endpoints.
package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/go-pantheon/fabrica-util/xid"
	account "github.com/go-pantheon/roma/gen/api/server/account/interface/account/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

var (
	ErrRejected  = errors.New("request rejected")
	ErrMismatch  = errors.New("unexpected response")
	ErrTransport = errors.New("exchange incomplete")
)

type Account struct {
	uid     int64
	ticket  string
	expires int64
}

// AccountError identifies the failed HTTP step without exposing the request or response.
type AccountError struct {
	Step string
	Err  error
}

func (e *AccountError) Error() string { return "account " + e.Step + " failed" }
func (e *AccountError) Unwrap() error { return e.Err }

func (a *Account) UID() int64 { return a.uid }

func randomName() string {
	var random [7]byte
	rand.Read(random[:])
	return "p" + hex.EncodeToString(random[:])
}

func Register(ctx context.Context, color string) (*Account, error) {
	return RegisterNamed(ctx, color, randomName())
}

var isolatedName = regexp.MustCompile(`^p[0-9a-f]{14}$`)

// RegisterNamed creates a fresh account for a fixed logical identity. Only
// the name is reproducible across independent runs, never the password.
func RegisterNamed(ctx context.Context, color, name string) (*Account, error) {
	transport := &http.Transport{DisableCompression: true}
	defer transport.CloseIdleConnections()
	return register(ctx, transport, color, name)
}

func register(ctx context.Context, transport http.RoundTripper, color, name string) (_ *Account, err error) {
	step := "register"
	defer func() {
		if err != nil {
			err = &AccountError{Step: step, Err: err}
		}
	}()
	if !isolatedName.MatchString(name) {
		return nil, ErrMismatch
	}
	c := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var random [13]byte
	rand.Read(random[:])
	password := hex.EncodeToString(random[:])
	reg := new(account.UsernameRegisterResponse)
	if err := post(ctx, c, "username/register", &account.UsernameRegisterRequest{Username: name, Password: password, Color: color}, reg); err != nil {
		return nil, err
	}
	id := reg.Info.GetAccountId()
	uid, err := decodeID(id)
	if err != nil || !reg.Info.GetRegister() || !validInfo(reg.Info) {
		return nil, ErrMismatch
	}
	step = "login"
	login := new(account.UsernameLoginResponse)
	if err := post(ctx, c, "username/login", &account.UsernameLoginRequest{Username: name, Password: password, Color: color}, login); err != nil {
		return nil, err
	}
	if login.Info.GetAccountId() != id || login.Info.GetRegister() || !validInfo(login.Info) {
		return nil, ErrMismatch
	}
	step = "refresh"
	refresh := new(account.RefreshResponse)
	if err := post(ctx, c, "refresh", &account.RefreshRequest{AccountId: id, Session: login.Info.Session}, refresh); err != nil {
		return nil, err
	}
	if refresh.Session == "" || refresh.SessionTimeout <= time.Now().Unix() {
		return nil, ErrMismatch
	}
	step = "token"
	ticket := new(account.TokenResponse)
	if err := post(ctx, c, "token", &account.TokenRequest{AccountId: id, Session: refresh.Session, Color: color}, ticket); err != nil {
		return nil, err
	}
	if ticket.Token == "" || ticket.Session == "" || min(ticket.TokenTimeout, ticket.SessionTimeout) <= time.Now().Unix() {
		return nil, ErrMismatch
	}
	return &Account{uid: uid, ticket: ticket.Token, expires: ticket.TokenTimeout}, nil
}

func validInfo(info *account.LoginInfo) bool {
	return info.GetSession() != "" && info.Token != "" && min(info.SessionTimeout, info.TokenTimeout) > time.Now().Unix()
}

func decodeID(id string) (int64, error) {
	uid, err := xid.DecodeID(id)
	if err != nil || uid <= 0 {
		return 0, ErrMismatch
	}
	check, err := xid.EncodeID(uid)
	if err != nil || check != id {
		return 0, ErrMismatch
	}
	return uid, nil
}

func post(ctx context.Context, c *http.Client, path string, in, out proto.Message) (err error) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	defer func() {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
	}()
	data, err := protojson.Marshal(in)
	if err != nil {
		return ErrMismatch
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://account:8100/accounts/v1/"+path, bytes.NewReader(data))
	if err != nil {
		return ErrTransport
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return ErrTransport
	}
	const limit = 64 << 10
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	closeErr := resp.Body.Close()
	if readErr != nil || closeErr != nil {
		return ErrTransport
	}
	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		return ErrRejected
	}
	if resp.StatusCode != http.StatusOK {
		return ErrTransport
	}
	if len(body) > limit || protojson.Unmarshal(body, out) != nil {
		return ErrMismatch
	}
	return nil
}
