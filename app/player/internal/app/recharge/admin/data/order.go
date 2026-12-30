package data

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/go-pantheon/fabrica-util/errors"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/admin/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/pkg"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/jackc/pgx/v5"
)

const (
	_tableName = "orders"
)

var _ domain.OrderRepo = (*orderPgRepo)(nil)

type orderPgRepo struct {
	log      *slog.Logger
	data     *pg.DB
	multiSID bool
}

func NewOrderPgRepo(data *pg.DB, logger *slog.Logger) (domain.OrderRepo, error) {
	multiSID, err := startup.MultiSIDEnabled()
	if err != nil {
		return nil, err
	}
	r := &orderPgRepo{
		data:     data,
		log:      logger.With("module", "player/recharge/admin/data/order"),
		multiSID: multiSID,
	}

	return r, nil
}

func (r *orderPgRepo) rejectIfMultiSID() error {
	if r.multiSID {
		return startup.ErrMultiSIDForbidden
	}
	return startup.RejectMultiSID()
}

func (r *orderPgRepo) GetByID(ctx context.Context, store pkg.Store, transId string) (*dbv1.OrderProto, error) {
	if err := r.rejectIfMultiSID(); err != nil {
		return nil, err
	}
	query := fmt.Sprintf(`SELECT (info::jsonb - 'token') || jsonb_build_object('purchased_at', COALESCE((info->>'purchased_ms')::bigint / 1000,(info->>'purchased_at')::bigint)), uid, store, trans_id, ack, ack_at
		FROM "%s" WHERE trans_id = $1 AND store = $2 LIMIT 1`, _tableName)

	row := r.data.QueryRowContext(ctx, query, transId, store)

	var (
		o        dbv1.OrderProto
		infoJson []byte
	)

	err := row.Scan(&infoJson, &o.Uid, &o.Store, &o.TransId, &o.Ack, &o.AckAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errors.Errorf("order not found, store: %s, transId: %s", store, transId)
		}

		return nil, errors.Wrapf(err, "failed to get order by transId, store: %s, transId: %s", store, transId)
	}

	if err = json.Unmarshal(infoJson, &o.Info); err != nil {
		return nil, errors.Wrapf(err, "failed to unmarshal order info")
	}

	return &o, nil
}

func (r *orderPgRepo) GetList(ctx context.Context, index, limit int64, cond *dbv1.OrderProto) (orders []*dbv1.OrderProto, total int64, err error) {
	if err := r.rejectIfMultiSID(); err != nil {
		return nil, 0, err
	}
	where, args := r.buildWhere(cond)
	countQuery := fmt.Sprintf(`SELECT COUNT(*) FROM "%s" %s`, _tableName, where)

	if err := r.data.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, errors.Wrapf(err, "failed to count orders")
	}

	if total == 0 {
		return nil, 0, nil
	}

	query := fmt.Sprintf(`SELECT (info::jsonb - 'token') || jsonb_build_object('purchased_at', COALESCE((info->>'purchased_ms')::bigint / 1000,(info->>'purchased_at')::bigint)), uid, store, trans_id, ack, ack_at FROM "%s" %s ORDER BY ack_at DESC LIMIT %d OFFSET %d`, _tableName, where, limit, index)

	rows, err := r.data.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, errors.Wrapf(err, "failed to get order list")
	}

	defer rows.Close()

	for rows.Next() {
		var (
			o        dbv1.OrderProto
			infoJson []byte
		)

		if err := rows.Scan(&infoJson, &o.Uid, &o.Store, &o.TransId, &o.Ack, &o.AckAt); err != nil {
			return nil, 0, errors.Wrapf(err, "failed to scan order")
		}

		err = json.Unmarshal(infoJson, &o.Info)
		if err != nil {
			return nil, 0, errors.Wrapf(err, "failed to unmarshal order info")
		}

		orders = append(orders, &o)
	}

	if err := rows.Err(); err != nil {
		return nil, 0, errors.Wrapf(err, "error reading order rows")
	}

	return orders, total, nil
}

func (r *orderPgRepo) UpdateAckStateByID(ctx context.Context, store pkg.Store, transId string, state dbv1.OrderAckState) error {
	if err := r.rejectIfMultiSID(); err != nil {
		return err
	}
	query := fmt.Sprintf(`UPDATE "%s" SET ack = $1, ack_at = $2 WHERE trans_id = $3 AND store = $4 AND ack IN ($5,$6) AND NOT (info::jsonb ? 'entitlement')`, _tableName)

	tag, err := r.data.ExecContext(ctx, query, int32(state), time.Now().Unix(), transId, store, int32(dbv1.OrderAckState_ORDER_ACK_STATE_PENDING), int32(dbv1.OrderAckState_ORDER_ACK_STATE_WAITING))
	if err != nil {
		return errors.Wrapf(err, "failed to update ack state, store: %s, transId: %s, state: %s", store, transId, state.String())
	}

	if res, err := tag.RowsAffected(); err != nil {
		return errors.Wrapf(err, "failed to get rows affected")
	} else if res == 0 {
		return xerrors.ErrDBRecordNotAffected
	}

	return nil
}

func (r *orderPgRepo) buildWhere(cond *dbv1.OrderProto) (string, []any) {
	if cond == nil {
		return "", nil
	}

	var (
		where []string
		args  []any
	)

	argId := 1

	if cond.Uid > 0 {
		where = append(where, fmt.Sprintf("uid = $%d", argId))
		args = append(args, cond.Uid)
		argId++
	}

	if cond.Store != "" {
		where = append(where, fmt.Sprintf("store = $%d", argId))
		args = append(args, cond.Store)
		argId++
	}

	if cond.TransId != "" {
		where = append(where, fmt.Sprintf("trans_id = $%d", argId))
		args = append(args, cond.TransId)
		argId++
	}

	if cond.Ack != int32(dbv1.OrderAckState_ORDER_ACK_STATE_UNSPECIFIED) {
		where = append(where, fmt.Sprintf("ack = $%d", argId))
		args = append(args, cond.Ack)
		argId++
	}

	if cond.Info != nil {
		if cond.Info.Token != "" {
			where = append(where, fmt.Sprintf("info->>'token' = $%d", argId))
			args = append(args, cond.Info.Token)
			argId++
		}

		if cond.Info.Env != "" {
			where = append(where, fmt.Sprintf("info->>'env' = $%d", argId))
			args = append(args, cond.Info.Env)
			argId++
		}

		if cond.Info.ProductId != "" {
			where = append(where, fmt.Sprintf("info->>'product_id' = $%d", argId))
			args = append(args, cond.Info.ProductId)
			argId++
		}

		if cond.Info.PurchasedAt > 0 {
			where = append(where, fmt.Sprintf("COALESCE((info->>'purchased_ms')::bigint / 1000,(info->>'purchased_at')::bigint) = $%d", argId))
			args = append(args, cond.Info.PurchasedAt)
		}
	}

	if len(where) == 0 {
		return "", nil
	}

	return "WHERE " + strings.Join(where, " AND "), args
}
