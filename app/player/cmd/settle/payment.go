package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/data"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/rechargeerrs"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/pkg"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/gamedata"
	msg "github.com/go-pantheon/roma/gen/api/client/message"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/settlement"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/timers"
	"github.com/jackc/pgx/v5"
)

type intent struct {
	orderKey
	Product int64 `json:"product"`
}
type payment struct {
	intent
	State string `json:"state"`
}

type payments struct {
	db      *pg.DB
	scope   string
	deliver bool
}

func (p payments) status(ctx context.Context, key orderKey) (payment, error) {
	var o payment
	o.orderKey = key
	var uid int64
	err := p.db.QueryRowContext(ctx, `SELECT uid,product,state FROM payment_intents WHERE store=$1 AND trans_id=$2`, key.Store, key.Transaction).Scan(&uid, &o.Product, &o.State)
	if errors.Is(err, pgx.ErrNoRows) {
		return payment{}, settlement.ErrNotFound
	}
	if err != nil {
		return payment{}, err
	}
	if uid != key.UID {
		return payment{}, settlement.ErrConflict
	}
	return o, nil
}

func (p payments) change(ctx context.Context, i intent, cancel bool) (payment, error) {
	var err error
	if cancel {
		_, err = p.db.ExecContext(ctx, `UPDATE payment_intents SET state='cancelled' WHERE store=$1 AND trans_id=$2 AND uid=$3 AND product=$4 AND state='pending'`,
			i.Store, i.Transaction, i.UID, i.Product)
	} else {
		_, err = p.db.ExecContext(ctx, `INSERT INTO payment_intents(store,trans_id,uid,product) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`,
			i.Store, i.Transaction, i.UID, i.Product)
	}
	if err != nil {
		return payment{}, err
	}
	o, err := p.status(ctx, i.orderKey)
	if err == nil && o.intent != i {
		return payment{}, settlement.ErrConflict
	}
	return o, err
}

func (p payments) Get(ctx context.Context, store pkg.Store, id string) (domain.Order, error) {
	o, err := data.OpenOrders(p.db).Get(ctx, store, id)
	if err != nil {
		return domain.Order{}, err
	}
	var confirmed bool
	err = p.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM payment_intents
 WHERE store=$1 AND trans_id=$2 AND uid=$3 AND product=$4 AND state='settled' AND digest=$5)`,
		store, id, o.UID, o.Info.Entitlement.ProductID, orderDigest(o)).Scan(&confirmed)
	if err != nil {
		return domain.Order{}, err
	}
	if !confirmed {
		return domain.Order{}, rechargeerrs.ErrConflict
	}
	return o, nil
}

func orderDigest(o domain.Order) string {
	// Apple may refresh the receipt envelope for the same verified purchase.
	if o.Store == pkg.StoreApple {
		o.Info.Token = ""
	}
	raw, _ := json.Marshal(o)
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:])
}

// Called only by RechargeDomain after store verification. The conditional
// transition serializes cancellation and credits under the provider's key.
func (p payments) InsertIfAbsent(ctx context.Context, o domain.Order) error {
	if !o.Valid() {
		return rechargeerrs.ErrConflict
	}
	info, err := json.Marshal(o.Info)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, p.db.GetPool(), func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE payment_intents SET state='settled',digest=$5
 WHERE store=$1 AND trans_id=$2 AND uid=$3 AND product=$4 AND state='pending'`,
			o.Store, o.TransID, o.UID, o.Info.Entitlement.ProductID, orderDigest(o))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			current, err := readIntent(ctx, tx, o)
			if err != nil {
				return err
			}
			if current == settlement.Settled {
				return nil
			}
			if current == settlement.Cancelled {
				return settlement.ErrCancelled
			}
			return settlement.ErrArbitration
		}
		_, err = tx.Exec(ctx, `WITH paid AS (
 INSERT INTO orders(store,trans_id,uid,info,ack,ack_at)
 VALUES ($1,$2,$3,$4,$5,extract(epoch from now())::bigint)
 RETURNING store,trans_id,uid,info)
 INSERT INTO settlement_outbox(source,business_id,uid,entitlement)
 SELECT store,trans_id,uid,info->'entitlement' FROM paid`, o.Store, o.TransID, o.UID, info, int32(dbv1.OrderAckState_ORDER_ACK_STATE_SUCCEEDED))
		if err != nil || !p.deliver {
			return err
		}
		if err := settlement.EnqueueDeliveryTx(ctx, tx, settlement.Delivery{
			Scope:   p.scope,
			Store:   string(o.Store),
			TransID: o.TransID,
			UID:     o.UID,
			Product: o.Info.Entitlement.ProductID,
			Cents:   o.Info.Entitlement.Cents,
			Prize:   o.Info.Entitlement.Prize,
		}); err != nil {
			return err
		}
		_, err = timers.ScheduleTx(ctx, tx, timers.Task{
			Key: timers.Key{
				Scope:   p.scope,
				SID:     startup.DefaultServerID,
				UID:     o.UID,
				Kind:    timers.KindPaymentDeliveryWakeup,
				TaskKey: string(o.Store) + ":" + o.TransID,
			},
			DueAt: time.Now().UTC(),
		})
		return err
	})
}

func readIntent(ctx context.Context, tx pgx.Tx, o domain.Order) (string, error) {
	var state string
	err := tx.QueryRow(ctx, `SELECT state FROM payment_intents WHERE store=$1 AND trans_id=$2 AND uid=$3 AND product=$4 AND (digest IS NULL OR digest=$5)`, o.Store, o.TransID, o.UID, o.Info.Entitlement.ProductID, orderDigest(o)).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", settlement.ErrConflict
	}
	return state, err
}

func loadPurchaseGameData(dir string) (err error) {
	if strings.TrimSpace(dir) == "" {
		return startup.Fail(startup.StageCatalogLoad, errors.New("catalog load failed"))
	}
	logState := startup.SilenceLogs()
	defer logState.Restore()
	defer func() {
		if recover() != nil {
			err = startup.Fail(startup.StageCatalogLoad, errors.New("catalog load failed"))
		}
	}()
	gamedata.Load(dir)
	return nil
}

func (p payments) verify(ctx context.Context, bc *conf.Bootstrap, dir string, v purchase) (any, error) {
	o, err := p.status(ctx, v.orderKey)
	if err != nil {
		return nil, err
	}
	if o.Product != v.Product {
		return nil, settlement.ErrConflict
	}
	switch o.State {
	case settlement.Cancelled:
		return nil, settlement.ErrCancelled
	case settlement.Arbitration:
		return nil, settlement.ErrArbitration
	}
	svc, err := domain.NewRechargeDomain(slog.Default(), bc.Label, bc.Recharge, p)
	if err != nil {
		return nil, err
	}
	if err := loadPurchaseGameData(dir); err != nil {
		return nil, err
	}
	arg := &msg.RechargeParamProto{ProductId: v.Product, Store: v.Store, Payload: []byte(v.Receipt)}
	return svc.VerifyRecharge(principal{ctx, v.UID}, arg, v.Product, v.Transaction)
}
