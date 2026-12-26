package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/go-pantheon/fabrica-util/xid"
	account "github.com/go-pantheon/roma/gen/api/server/account/interface/account/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const largeUID int64 = 1<<55 + 1001
const marker = "PRIVATE-RESPONSE"

func encoded(t *testing.T, uid int64) string {
	t.Helper()
	s, err := xid.EncodeID(uid)
	if err != nil {
		t.Fatal("encode synthetic UID")
	}
	return s
}

type accountPeer struct {
	t            *testing.T
	id, fault    string
	calls, limit int
	registration account.UsernameRegisterRequest
}

func (p *accountPeer) RoundTrip(r *http.Request) (*http.Response, error) {
	p.calls++
	if p.calls > p.limit {
		p.t.Fatal("continued after failure or redirect")
	}
	paths := []string{"username/register", "username/login", "refresh", "token"}
	if r.URL.String() != "http://account:8100/accounts/v1/"+paths[p.calls-1] || r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" {
		p.t.Fatal("wrong HTTP target or method")
	}
	deadline, ok := r.Context().Deadline()
	if !ok || time.Until(deadline) > time.Second {
		p.t.Fatal("missing request budget")
	}
	b, err := io.ReadAll(r.Body)
	check(p.t, r.Body.Close())
	check(p.t, err)
	wire, err := protojson.Marshal(p.reply(b))
	check(p.t, err)
	resp := &http.Response{StatusCode: 200, Header: make(http.Header), Request: r}
	if p.calls == p.limit {
		switch p.fault {
		case "redirect":
			resp.StatusCode = 307
			resp.Header.Set("Location", "http://elsewhere.invalid/"+marker)
		case "error body":
			resp.StatusCode = 400
			wire = []byte(marker)
		case "malformed":
			wire = []byte(marker)
		case "lost reply":
			return nil, errors.New(marker)
		case "interrupted body":
			resp.Body = io.NopCloser(io.MultiReader(strings.NewReader(marker), iotest.ErrReader(io.ErrUnexpectedEOF)))
			return resp, nil
		}
	}
	resp.Body = io.NopCloser(strings.NewReader(string(wire)))
	return resp, nil
}

func (p *accountPeer) reply(b []byte) proto.Message {
	until := time.Now().Add(time.Minute).Unix()
	info := &account.LoginInfo{AccountId: p.id, Session: fmt.Sprintf("s%d", p.calls), SessionTimeout: until, Token: "old", TokenTimeout: until}
	switch p.calls {
	case 1:
		if protojson.Unmarshal(b, &p.registration) != nil || p.registration.Username == "" || p.registration.Password == "" || p.registration.Color != "blue" {
			p.t.Fatal("registration")
		}
		info.Register = p.fault != "register false"
		return &account.UsernameRegisterResponse{Info: info}
	case 2:
		var login account.UsernameLoginRequest
		if protojson.Unmarshal(b, &login) != nil || login.Username != p.registration.Username || login.Password != p.registration.Password || login.Color != "blue" {
			p.t.Fatal("login")
		}
		if p.fault == "identity" {
			info.AccountId = encoded(p.t, largeUID+1)
		}
		if p.fault == "login expired" {
			info.SessionTimeout = 1
		}
		info.Register = p.fault == "login true"
		return &account.UsernameLoginResponse{Info: info}
	case 3:
		var refresh account.RefreshRequest
		if protojson.Unmarshal(b, &refresh) != nil || refresh.AccountId != p.id || refresh.Session != "s2" {
			p.t.Fatal("refresh did not use login session")
		}
		if p.fault == "refresh expired" {
			until = 1
		}
		return &account.RefreshResponse{Session: "refreshed", SessionTimeout: until}
	default:
		var token account.TokenRequest
		if protojson.Unmarshal(b, &token) != nil || token.AccountId != p.id || token.Session != "refreshed" || token.Color != "blue" {
			p.t.Fatal("token did not use refreshed session")
		}
		reply := &account.TokenResponse{Session: "renewed", SessionTimeout: until, Token: "fresh", TokenTimeout: until}
		if p.fault == "token expired" {
			reply.TokenTimeout = 1
		}
		if p.fault == "token session missing" {
			reply.Session = ""
		}
		return reply
	}
}

func TestAccountChain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		fault string
		calls int
	}{
		{"", 4}, {"redirect", 1}, {"error body", 1}, {"identity", 2}, {"login expired", 2},
		{"register false", 1}, {"login true", 2},
		{"refresh expired", 3}, {"token expired", 4}, {"token session missing", 4},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			t.Parallel()
			p := &accountPeer{t: t, id: encoded(t, largeUID), fault: tc.fault, limit: tc.calls}
			a, err := register(context.Background(), p, "blue", randomName())
			if p.calls != tc.calls {
				t.Fatalf("got %d calls, want %d", p.calls, tc.calls)
			}
			if tc.fault == "" {
				if err != nil || a.UID() != largeUID || a.ticket != "fresh" {
					t.Fatal("wrong final ticket or truncated identity")
				}
			} else if err == nil || strings.Contains(err.Error(), marker) || strings.Contains(err.Error(), p.registration.Password) {
				t.Fatal("failure missed or sensitive data leaked")
			}
			if tc.fault == "register false" || tc.fault == "login true" {
				failure, ok := errors.AsType[*AccountError](err)
				if !ok || failure.Step != []string{"register", "login"}[tc.calls-1] || !errors.Is(err, ErrMismatch) {
					t.Fatal("wrong registration flag must fail at the corresponding step")
				}
			}
		})
	}
}

func TestAccountStepFailures(t *testing.T) {
	t.Parallel()
	for i, step := range []string{"register", "login", "refresh", "token"} {
		for _, tc := range []struct {
			fault string
			want  error
		}{
			{"lost reply", ErrTransport},
			{"interrupted body", ErrTransport},
			{"error body", ErrRejected},
			{"malformed", ErrMismatch},
		} {
			t.Run(step+"/"+tc.fault, func(t *testing.T) {
				t.Parallel()
				p := &accountPeer{t: t, id: encoded(t, largeUID), fault: tc.fault, limit: i + 1}
				a, err := register(t.Context(), p, "blue", randomName())
				if a != nil || p.calls != i+1 || !errors.Is(err, tc.want) {
					t.Fatal("wrong failure classification or request count")
				}
				failure, ok := errors.AsType[*AccountError](err)
				if !ok || failure.Step != step {
					t.Fatal("missing or incorrect account step")
				}
				for _, e := range []error{err, failure.Err} {
					if strings.Contains(e.Error(), marker) || strings.Contains(e.Error(), p.registration.Password) {
						t.Fatal("sensitive account error")
					}
				}
			})
		}
	}
}

func TestRegisterNamed(t *testing.T) {
	t.Parallel()
	const name = "p01234567abcdef"
	for _, n := range []string{name, "p00000000000000", "pffffffffffffff"} {
		var previous string
		for range 2 {
			p := &accountPeer{t: t, id: encoded(t, largeUID), limit: 4}
			a, err := register(t.Context(), p, "blue", n)
			if err != nil || p.calls != 4 || a.UID() != largeUID || a.ticket != "fresh" || p.registration.Username != n {
				t.Fatal("named account chain failed")
			}
			password := p.registration.Password
			if password == previous || len(password) < 8 || len(password) > 32 {
				t.Fatal("password not independent of logical identity or outside account limits")
			}
			previous = password
		}
	}
	first, second := randomName(), randomName()
	if first == second || !regexp.MustCompile(`^p[0-9a-f]{14}$`).MatchString(first) {
		t.Fatal("random registration lost the isolated namespace")
	}
	p := &accountPeer{t: t, id: encoded(t, largeUID), limit: 1, fault: "error body"}
	a, err := register(t.Context(), p, "blue", name)
	if a != nil || !errors.Is(err, ErrRejected) || p.calls != 1 || strings.Contains(err.Error(), name) || strings.Contains(err.Error(), p.registration.Password) {
		t.Fatal("named rejection leaked or proceeded to login")
	}
}

func TestRegisterNamedInvalid(t *testing.T) {
	t.Parallel()
	for _, name := range []string{
		"", "p", "p01234567abcde", "p01234567abcdef0", "P01234567abcdef", "x01234567abcdef",
		"p01234567abcdeF", "p01234567abcdeg", "p01234567abcde/", "p01234567abcde ", "p01234567abcdef\n",
		" p01234567abcdef", "p01234567abcde\x00", "p01234567abcde界", marker,
	} {
		p := &accountPeer{t: t, limit: 0}
		a, err := register(t.Context(), p, "blue", name)
		if a != nil || !errors.Is(err, ErrMismatch) || p.calls != 0 || strings.Contains(err.Error(), marker) {
			t.Fatal("unsafe name accepted, sent or echoed")
		}
	}
}
