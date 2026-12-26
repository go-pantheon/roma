// Command settle handles one authenticated backend job on stdin. There is no
// network listener. The invoking server owns UID binding and match authority.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/go-kratos/kratos/v3/config"
	"github.com/go-kratos/kratos/v3/config/env"
	"github.com/go-kratos/kratos/v3/config/file"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/rechargeerrs"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/pkg"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/pkg/settlement"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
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
type cancellation struct {
	matchKey
	Generation int64 `json:"generation"`
}
type decision struct {
	settlement.Terms
	Winner *int64 `json:"winner"`
}

func decode(op string, in io.Reader) (any, error) {
	raw, err := io.ReadAll(io.LimitReader(in, maxBytes+1))
	if err != nil || len(raw) > maxBytes || !strings.HasPrefix(strings.TrimSpace(string(raw)), "{") {
		return nil, errInput
	}
	read := func(v any) bool { return json.Unmarshal(raw, v, json.RejectUnknownMembers(true)) == nil }
	switch op {
	case "init", "recover", "worker":
		var empty struct{}
		if read(&empty) {
			return empty, nil
		}
	case "match":
		var k matchKey
		if read(&k) && k.ID > 0 {
			return k, nil
		}
	case "register":
		var t settlement.Terms
		if read(&t) && t.Valid() {
			return t, nil
		}
	case "cancel":
		var c cancellation
		if read(&c) && c.ID > 0 && c.Generation > 0 {
			return c, nil
		}
	case "settle":
		var d decision
		if read(&d) && d.Valid() && d.Winner != nil && (*d.Winner == 0 || *d.Winner == d.PlayerA || *d.Winner == d.PlayerB) {
			return settlement.Agreement{Terms: d.Terms, Winner: *d.Winner}, nil
		}
	default:
		return decodePayment(op, read)
	}
	return nil, errInput
}
func decodePayment(op string, read func(any) bool) (any, error) {
	switch op {
	case "authorize", "cancel-order":
		var i intent
		if read(&i) && i.valid() && i.Product > 0 {
			return i, nil
		}
	case "purchase":
		var p purchase
		if read(&p) && p.valid() && p.Product > 0 && p.Receipt != "" {
			return p, nil
		}
	case "entitlement", "order":
		var k orderKey
		if read(&k) && k.valid() {
			return k, nil
		}
	}
	return nil, errInput
}

func execute(ctx context.Context, db *pg.DB, bc *conf.Bootstrap, dir, op string, cmd any) (any, error) {
	label := bc.GetLabel()
	mc := bc.GetData().GetMongo()
	if label.GetProfile() == "" || label.GetColor() == "" || mc.GetDatabase() == "" {
		return nil, errors.New("missing settlement scope")
	}
	encode := base64.RawURLEncoding.EncodeToString
	scope := encode([]byte(label.Profile)) + "/" + encode([]byte(label.Color)) + "/" + encode([]byte(mc.Database))
	if op == "init" {
		if err := pkg.EnsureOrders(db); err != nil {
			return nil, err
		}
		return "ready", settlement.Init(ctx, db, scope)
	}
	var evidence *settlement.Evidence
	if op == "cancel" || op == "register" || op == "settle" || op == "recover" || op == "worker" {
		if mc.Source == "" {
			return nil, errors.New("missing mongo source")
		}
		source := mc.Source
		if !strings.Contains(source, "://") {
			source = "mongodb://" + source
		}
		client, err := mongo.Connect(options.Client().ApplyURI(source).SetRetryWrites(false).SetServerSelectionTimeout(4 * time.Second))
		if err != nil {
			return nil, err
		}
		defer func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if client.Disconnect(closeCtx) != nil {
				fmt.Fprintln(os.Stderr, "mongo disconnect failed")
			}
		}()
		evidence = settlement.NewEvidence(client.Database(mc.Database))
	}
	svc, err := settlement.Open(ctx, db, scope, evidence)
	if err != nil {
		return nil, err
	}
	pay := payments{db}
	switch v := cmd.(type) {
	case settlement.Terms:
		return svc.Register(ctx, v)
	case cancellation:
		return svc.Cancel(ctx, v.ID, v.Generation)
	case matchKey:
		return svc.Get(ctx, v.ID)
	case settlement.Agreement:
		return svc.Settle(ctx, v)
	case intent:
		return pay.change(ctx, v, op == "cancel-order")
	case orderKey:
		if op == "order" {
			return pay.status(ctx, v)
		}
		return domain.GetEntitlement(principal{ctx, v.UID}, pay, pkg.Store(v.Store), v.Transaction)
	case purchase:
		return pay.verify(ctx, bc, dir, v)
	case struct{}:
		if op == "worker" {
			return "stopped", work(ctx, svc)
		}
		return svc.Recover(ctx)
	}
	return nil, errInput
}

func work(ctx context.Context, svc *settlement.Service) error {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		batch, cancel := context.WithTimeout(ctx, 45*time.Second)
		_, err := svc.Recover(batch)
		cancel()
		if err != nil && ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "settlement recovery incomplete")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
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
	var ctx context.Context
	var cancel context.CancelFunc
	if op == "worker" {
		ctx, cancel = signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	} else {
		ctx, cancel = context.WithTimeout(context.Background(), 45*time.Second)
	}
	defer cancel()
	result, err := execute(ctx, pg.NewDB(pool), &bc, dir, op, cmd)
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
	case errors.Is(err, settlement.ErrPending):
		return "pending"
	case errors.Is(err, settlement.ErrCancelled):
		return "cancelled"
	case errors.Is(err, settlement.ErrArbitration):
		return "arbitration required"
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
		fmt.Fprintln(os.Stderr, "usage: settle [flags] init|authorize|purchase|order|cancel-order|entitlement|register|settle|cancel|match|recover|worker")
		os.Exit(2)
	}
	if err := run(flag.Arg(0), *path, *dir, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, report(err))
		os.Exit(1)
	}
}
