// Command settle handles one authenticated backend job on stdin. There is no
// network listener. The invoking server owns UID binding and match authority.
package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/go-kratos/kratos/v3/config"
	"github.com/go-kratos/kratos/v3/config/env"
	"github.com/go-kratos/kratos/v3/config/file"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-util/data/db/pg"
	orders "github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/data"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/rechargeerrs"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/pkg"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/gamedata"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/settlement"
)

const maxBytes = 1 << 20

var errInput = errors.New("invalid command")

type principal struct {
	context.Context
	id int64
}

func (p principal) UID() int64 { return p.id }

type orderKey struct {
	UID         int64  `json:"uid"`
	Store       string `json:"store"`
	Transaction string `json:"transaction"`
}

func (k orderKey) valid() bool {
	_, err := pkg.StoreFromString(k.Store)
	return err == nil && k.UID > 0 && strings.TrimSpace(k.Transaction) != ""
}

type purchase struct {
	orderKey
	Product int64  `json:"product"`
	Receipt string `json:"receipt"`
}
type matchKey struct {
	ID int64 `json:"match_id"`
}
type decision struct {
	matchKey
	A      int64  `json:"player_a"`
	B      int64  `json:"player_b"`
	Winner *int64 `json:"winner"`
	Points int64  `json:"points"`
}

func decode(op string, in io.Reader) (any, error) {
	raw, err := io.ReadAll(io.LimitReader(in, maxBytes+1))
	if err != nil || len(raw) > maxBytes {
		return nil, errInput
	}
	read := func(v any) bool { return json.Unmarshal(raw, v, json.RejectUnknownMembers(true)) == nil }
	switch op {
	case "settle":
		var d decision
		if read(&d) && d.ID > 0 && d.Winner != nil && d.A > 0 && d.B > 0 && d.A != d.B && d.Points > 0 && (*d.Winner == 0 || *d.Winner == d.A || *d.Winner == d.B) {
			return settlement.Agreement{MatchID: d.ID, PlayerA: d.A, PlayerB: d.B, Winner: *d.Winner, Points: d.Points}, nil
		}
	case "match":
		var k matchKey
		if read(&k) && k.ID > 0 {
			return k, nil
		}
	case "purchase":
		var p purchase
		if read(&p) && p.valid() && p.Product > 0 && p.Receipt != "" {
			return p, nil
		}
	case "entitlement":
		var k orderKey
		if read(&k) && k.valid() {
			return k, nil
		}
	}
	return nil, errInput
}

func execute(ctx context.Context, db *pg.DB, bc *conf.Bootstrap, dir string, cmd any) (any, error) {
	switch v := cmd.(type) {
	case matchKey:
		return settlement.OpenPostgres(db).Get(ctx, v.ID)
	case settlement.Agreement:
		svc, err := settlement.NewPostgres(ctx, db)
		if err != nil {
			return nil, err
		}
		return svc.Settle(ctx, v)
	case orderKey:
		return domain.GetEntitlement(principal{ctx, v.UID}, orders.OpenOrders(db), pkg.Store(v.Store), v.Transaction)
	case purchase:
		repo, err := orders.NewOrderPgRepo(db, slog.Default())
		if err != nil {
			return nil, err
		}
		svc, err := domain.NewRechargeDomain(slog.Default(), bc.Label, bc.Recharge, repo)
		if err != nil {
			return nil, err
		}
		gamedata.Load(dir)
		arg := &msg.RechargeParamProto{ProductId: v.Product, Store: v.Store, Payload: []byte(v.Receipt)}
		return svc.VerifyRecharge(principal{ctx, v.UID}, arg, v.Product, v.Transaction)
	}
	return nil, errInput
}

func run(op, path, dir string, in io.Reader, out io.Writer) (err error) {
	cmd, err := decode(op, in)
	if err != nil {
		return err
	}
	c := config.New(config.WithSource(env.NewSource(profile.OrgPrefix), file.NewSource(path)))
	defer func() { err = errors.Join(err, c.Close()) }()
	if err = c.Load(); err != nil {
		return err
	}
	var bc conf.Bootstrap
	if err = c.Scan(&bc); err != nil {
		return err
	}
	confDB := bc.GetData().GetPostgresql()
	if confDB.GetDatabase() == "" || confDB.GetSource() == "" {
		return errors.New("missing database")
	}
	pool, cleanup, err := pg.NewPool(pg.NewConfig(confDB.Source, confDB.Database))
	if err != nil {
		return err
	}
	defer cleanup()
	if pool.Config().ConnConfig.Database != confDB.Database {
		return errors.New("database mismatch")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	result, err := execute(ctx, pg.NewDB(pool), &bc, dir, cmd)
	if err != nil {
		return err
	}
	return json.MarshalWrite(out, result)
}

func report(err error) string {
	switch {
	case errors.Is(err, errInput):
		return "invalid request"
	case errors.Is(err, settlement.ErrConflict), errors.Is(err, rechargeerrs.ErrConflict):
		return "conflict"
	case errors.Is(err, settlement.ErrNotFound), errors.Is(err, rechargeerrs.ErrNotFound):
		return "not found or unconfirmed"
	default:
		return "unconfirmed; query the original transaction or match ID"
	}
}
func main() {
	path := flag.String("conf", "app/player/configs", "player configuration")
	dir := flag.String("gamedata", "gen/gamedata/json", "catalog directory")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: settle [flags] purchase|entitlement|settle|match")
		os.Exit(2)
	}
	if err := run(flag.Arg(0), *path, *dir, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, report(err))
		os.Exit(1)
	}
}
