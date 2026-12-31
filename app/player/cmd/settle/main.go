// Command settle handles one authenticated backend job on stdin. There is no
// network listener. The invoking server owns UID binding and match authority.
package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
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
	"github.com/go-pantheon/roma/gamedata"
	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/go-pantheon/roma/pkg/startup"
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

type deliveryStatusKey struct {
	UID         int64   `json:"uid"`
	Store       *string `json:"store"`
	Transaction *string `json:"transaction"`
}

type deliveryRecoverPayload struct {
	orderKey
	Action          string `json:"action"`
	ExpectedVersion int64  `json:"expected_version"`
	Reason          string `json:"reason"`
	ScheduleWakeup  bool   `json:"schedule_wakeup"`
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
		return decodePayment(op, raw, read)
	}
	return nil, errInput
}
func decodePayment(op string, raw []byte, read func(any) bool) (any, error) {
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
	case "delivery-status":
		return decodeDeliveryStatus(raw, read)
	case "delivery-recover":
		var r deliveryRecoverPayload
		if !read(&r) || !r.valid() {
			return nil, errInput
		}
		req := settlement.DeliveryRecoverRequest{
			UID:             r.UID,
			Store:           r.Store,
			TransID:         r.Transaction,
			Action:          settlement.DeliveryRecoverAction(r.Action),
			ExpectedVersion: r.ExpectedVersion,
			Reason:          r.Reason,
			ScheduleWakeup:  r.ScheduleWakeup,
		}
		if !req.Valid() {
			return nil, errInput
		}
		return req, nil
	}
	return nil, errInput
}

func decodeDeliveryStatus(raw []byte, read func(any) bool) (any, error) {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, errInput
	}
	_, hasStore := fields["store"]
	_, hasTx := fields["transaction"]
	if hasStore != hasTx {
		return nil, errInput
	}
	var q deliveryStatusKey
	if !read(&q) || q.UID <= 0 {
		return nil, errInput
	}
	if !hasStore {
		return q, nil
	}
	if q.Store == nil || q.Transaction == nil {
		return nil, errInput
	}
	if _, err := pkg.StoreFromString(*q.Store); err != nil || strings.TrimSpace(*q.Transaction) == "" {
		return nil, errInput
	}
	return q, nil
}

func loadCatalogItemMaxLookup(dir string) (lookup settlement.ItemMaxLookup) {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	logState := startup.SilenceLogs()
	defer logState.Restore()
	defer func() {
		if recover() != nil {
			lookup = nil
		}
	}()
	gamedata.Load(dir)
	return func(itemID int64) (uint64, bool) {
		item := gamedata.GetResourceItemData(itemID)
		if item == nil {
			return 0, false
		}
		return item.Max(), true
	}
}

func ensureSettleAllowed() error {
	if err := startup.RejectMultiSID(); err != nil {
		if errors.Is(err, startup.ErrMultiSIDForbidden) {
			return fmt.Errorf("%w: settle is disabled in multi-SID mode", err)
		}
		return err
	}
	return nil
}

func openSettlementEvidence(mc *conf.Data_Mongo) (*settlement.Evidence, func(), error) {
	if mc.Source == "" {
		return nil, nil, errors.New("missing mongo source")
	}
	source := mc.Source
	if !strings.Contains(source, "://") {
		source = "mongodb://" + source
	}
	client, err := mongo.Connect(options.Client().ApplyURI(source).SetRetryWrites(false).SetServerSelectionTimeout(4 * time.Second))
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if client.Disconnect(closeCtx) != nil {
			fmt.Fprintln(os.Stderr, "mongo disconnect failed")
		}
	}
	return settlement.NewEvidence(client.Database(mc.Database)), cleanup, nil
}

func execute(ctx context.Context, db *pg.DB, bc *conf.Bootstrap, dir, op string, cmd any) (any, error) {
	if err := ensureSettleAllowed(); err != nil {
		return nil, err
	}
	label := bc.GetLabel()
	mc := bc.GetData().GetMongo()
	scope, err := settlement.DeliveryScope(label.GetProfile(), label.GetColor(), mc.GetDatabase())
	if err != nil {
		return nil, errors.New("missing settlement scope")
	}
	if op == "delivery-status" {
		q, ok := cmd.(deliveryStatusKey)
		if !ok {
			return nil, errInput
		}
		query := settlement.DeliveryStatusQuery{UID: q.UID}
		if q.Store != nil && q.Transaction != nil {
			query.Store = *q.Store
			query.TransID = *q.Transaction
		}
		return settlement.InspectDeliveryStatus(ctx, db, scope, query, loadCatalogItemMaxLookup(dir))
	}
	if op == "delivery-recover" {
		req, ok := cmd.(settlement.DeliveryRecoverRequest)
		if !ok {
			return nil, errInput
		}
		return settlement.RecoverDelivery(ctx, db, scope, req, loadCatalogItemMaxLookup(dir))
	}
	deliver, err := settlement.DeliveryEnabled()
	if err != nil {
		return nil, err
	}
	if op == "init" {
		if err := pkg.EnsureOrders(db); err != nil {
			return nil, err
		}
		return "ready", settlement.Init(ctx, db, scope)
	}
	var evidence *settlement.Evidence
	if op == "cancel" || op == "register" || op == "settle" || op == "recover" || op == "worker" {
		var closeEvidence func()
		evidence, closeEvidence, err = openSettlementEvidence(mc)
		if err != nil {
			return nil, err
		}
		defer closeEvidence()
	}
	svc, err := settlement.Open(ctx, db, scope, evidence)
	if err != nil {
		return nil, err
	}
	pay := payments{db: db, scope: scope, deliver: deliver}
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

func validateSettleBootstrap(bc *conf.Bootstrap, op string) error {
	if err := ensureSettleAllowed(); err != nil {
		return err
	}
	confDB := bc.GetData().GetPostgresql()
	if confDB.GetDatabase() == "" || confDB.GetSource() == "" {
		return errors.New("missing database")
	}
	label := bc.GetLabel()
	mc := bc.GetData().GetMongo()
	if _, err := settlement.DeliveryScope(label.GetProfile(), label.GetColor(), mc.GetDatabase()); err != nil {
		return errors.New("missing settlement scope")
	}
	if op != "delivery-status" && op != "delivery-recover" {
		if _, err := settlement.DeliveryEnabled(); err != nil {
			return err
		}
	}
	switch op {
	case "cancel", "register", "settle", "recover", "worker":
		if mc.GetSource() == "" {
			return errors.New("missing mongo source")
		}
	}
	return nil
}

func loadSettleConfig(path string, bc *conf.Bootstrap) error {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return startup.Fail(startup.StageConfigPath, err)
	}
	return startup.LoadSnapshot(
		[]config.Source{
			env.NewSource(profile.OrgPrefix),
			file.NewSource(absPath),
		},
		bc,
	)
}

func run(op, path, dir string, in io.Reader, out io.Writer) (err error) {
	defer startup.Recover(&err)

	cmd, err := decode(op, in)
	if err != nil {
		return err
	}
	logState := startup.SilenceLogs()
	defer logState.Restore()

	var bc conf.Bootstrap
	if err = loadSettleConfig(path, &bc); err != nil {
		return err
	}
	if err = validateSettleBootstrap(&bc, op); err != nil {
		return startup.Fail(startup.StageConfigRequired, err)
	}
	confDB := bc.GetData().GetPostgresql()
	pool, cleanup, err := pg.NewPool(pg.NewConfig(confDB.Source, confDB.Database))
	if err != nil {
		return startup.Fail(startup.StageDependencyInit, err)
	}
	defer func() {
		if stage, ok := startup.StageOf(err); ok && stage == startup.StageCatalogLoad {
			s := startup.SilenceLogs()
			defer s.Restore()
		}
		cleanup()
	}()
	if pool.Config().ConnConfig.Database != confDB.Database {
		return startup.Fail(startup.StageDependencyInit, errors.New("database mismatch"))
	}
	logState.Restore()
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
	if stage, ok := startup.StageOf(err); ok {
		return startup.FormatFailure("settle", stage)
	}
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

const settleUsage = "usage: settle [flags] init|authorize|purchase|order|cancel-order|entitlement|delivery-status|delivery-recover|register|settle|cancel|match|recover|worker"

func runCLI(args []string, in io.Reader, out io.Writer) error {
	flags := flag.NewFlagSet("settle", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("conf", "app/player/configs", "player configuration")
	dir := flags.String("gamedata", "gen/gamedata/json", "catalog directory")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			startup.WriteUsage(os.Stderr, settleUsage, flags)
			return nil
		}
		return startup.Fail(startup.StageArguments, errors.New("invalid settle arguments"))
	}
	if flags.NArg() != 1 {
		return startup.Fail(startup.StageArguments, errors.New("invalid settle arguments"))
	}
	return run(flags.Arg(0), *path, *dir, in, out)
}

func main() {
	if err := runCLI(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, report(err))
		os.Exit(startup.ExitCode(err))
	}
}
