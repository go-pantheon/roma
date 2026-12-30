package data

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/rechargeerrs"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/pkg"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/jackc/pgx/v5"
)

type orderPgRepo struct {
	data     *pg.DB
	multiSID bool
}

func NewOrderPgRepo(db *pg.DB, _ *slog.Logger) (domain.OrderRepo, error) {
	multiSID, err := startup.MultiSIDEnabled()
	if err != nil {
		return nil, err
	}
	return &orderPgRepo{data: db, multiSID: multiSID}, nil
}

func OpenOrders(db *pg.DB) domain.OrderRepo { return &orderPgRepo{data: db} }

func (r *orderPgRepo) rejectIfMultiSID() error {
	if r.multiSID {
		return startup.ErrMultiSIDForbidden
	}
	return startup.RejectMultiSID()
}

func (r *orderPgRepo) InsertIfAbsent(ctx context.Context, o domain.Order) error {
	if err := r.rejectIfMultiSID(); err != nil {
		return err
	}
	if !o.Valid() {
		return rechargeerrs.ErrConflict
	}
	info, err := json.Marshal(o.Info)
	if err != nil {
		return err
	}
	_, err = r.data.ExecContext(ctx, `INSERT INTO orders (store,trans_id,uid,info,ack,ack_at)
 VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (store,trans_id) DO NOTHING`,
		o.Store, o.TransID, o.UID, info, int32(dbv1.OrderAckState_ORDER_ACK_STATE_SUCCEEDED), time.Now().Unix())
	return err
}

func (r *orderPgRepo) Get(ctx context.Context, store pkg.Store, id string) (domain.Order, error) {
	if err := r.rejectIfMultiSID(); err != nil {
		return domain.Order{}, err
	}
	var raw []byte
	var ack int32
	o := domain.Order{Store: store, TransID: id}
	err := r.data.QueryRowContext(ctx, `SELECT uid,info,ack FROM orders WHERE store=$1 AND trans_id=$2`, store, id).Scan(&o.UID, &raw, &ack)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Order{}, rechargeerrs.ErrNotFound
	}
	if err != nil {
		return domain.Order{}, err
	}
	if ack != int32(dbv1.OrderAckState_ORDER_ACK_STATE_SUCCEEDED) || json.Unmarshal(raw, &o.Info) != nil || !o.Valid() {
		return domain.Order{}, rechargeerrs.ErrConflict
	}
	return o, nil
}
