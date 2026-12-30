package domain

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"math"
	"strings"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/rechargeerrs"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/pkg"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/startup"
)

const ttl = 10 * time.Second

type Purchase struct {
	App         string `json:"app"`
	ProductID   string `json:"product_id"`
	PurchasedMS int64  `json:"purchased_ms"`
	Token       string `json:"token"`
}

type transaction struct {
	id string
	Purchase
}

type Entitlement struct {
	ProductID int64            `json:"product_id"`
	Cents     int64            `json:"cents"`
	Prize     map[int64]uint64 `json:"prize"`
}

type OrderInfo struct {
	Purchase
	Entitlement Entitlement `json:"entitlement"`
}

type Order struct {
	Store   pkg.Store
	TransID string
	UID     int64
	Info    OrderInfo
}

func (o Order) Valid() bool {
	_, err := pkg.StoreFromString(string(o.Store))
	e := o.Info.Entitlement
	return err == nil && o.UID > 0 && strings.TrimSpace(o.TransID) != "" &&
		o.Info.App != "" && o.Info.ProductID != "" && o.Info.Token != "" && o.Info.PurchasedMS > 0 &&
		e.ProductID > 0 && e.Cents > 0
}

func (o Order) matches(other Order) bool {
	// A refreshed Apple receipt can contain the same transaction in a different envelope.
	if o.Store == pkg.StoreApple {
		other.Info.Token = o.Info.Token
	}
	a, b := o.Info.Entitlement, other.Info.Entitlement
	return o.Store == other.Store && o.TransID == other.TransID && o.UID == other.UID &&
		o.Info.Purchase == other.Info.Purchase && a.ProductID == b.ProductID && a.Cents == b.Cents && maps.Equal(a.Prize, b.Prize)
}

type OrderRepo interface {
	// InsertIfAbsent never overwrites an order. Get decides whether a replay matches.
	InsertIfAbsent(ctx context.Context, order Order) error
	Get(ctx context.Context, store pkg.Store, transID string) (Order, error)
}

// Principal is supplied by an authenticated session or a trusted server job.
type Principal interface {
	context.Context
	UID() int64
}

type RechargeDomain struct {
	repo   OrderRepo
	google *googleCli
	apple  *appleCli
}

func NewRechargeDomain(_ *slog.Logger, label *conf.Label, c *conf.Recharge, repo OrderRepo) (*RechargeDomain, error) {
	if !profile.IsProdStr(label.GetProfile()) {
		return nil, rechargeerrs.ErrProfileDev
	}
	var google *googleCli
	var err error
	if c.GetGoogle() != nil && c.Google.GetJson() != "" {
		google, err = newGoogleCli(c.GetGoogle())
	}
	if err != nil {
		return nil, err
	}
	return &RechargeDomain{repo: repo, google: google, apple: newAppleCli(c.GetApple())}, nil
}

func (do *RechargeDomain) VerifyRecharge(ctx Principal, arg *climsg.RechargeParamProto, productID int64, txID string) (*Entitlement, error) {
	if err := startup.RejectMultiSID(); err != nil {
		return nil, err
	}
	if ctx.UID() <= 0 || strings.TrimSpace(txID) == "" || len(arg.GetPayload()) == 0 {
		return nil, rechargeerrs.ErrApiVerify
	}
	if productID <= 0 || arg.ProductId != productID {
		return nil, rechargeerrs.ErrProductId
	}
	d := gamedata.GetRechargeProductData(productID)
	if d == nil || d.ProductID == 0 || d.ProductID > math.MaxInt64 || d.Price == 0 || d.Price > math.MaxInt64 {
		return nil, rechargeerrs.ErrProductId
	}
	grant := Entitlement{ProductID: productID, Cents: int64(d.Price), Prize: maps.Clone(d.Prize)}
	store := pkg.Store(arg.Store)
	var txs []transaction
	var err error
	switch store {
	case pkg.StoreGoogle:
		if do.google == nil {
			return nil, rechargeerrs.ErrApiVerify
		}
		txs, err = do.google.verifyReceipt(ctx, arg.Payload, int64(d.ProductID))
	case pkg.StoreApple:
		txs, err = do.apple.verifyReceipt(ctx, arg.Payload, int64(d.ProductID), txID)
	default:
		return nil, rechargeerrs.ErrRechargeType
	}
	if err != nil {
		return nil, err
	}
	var selected *transaction
	for i := range txs {
		if txs[i].id != txID {
			continue
		}
		if selected != nil {
			return nil, rechargeerrs.ErrConflict
		}
		selected = &txs[i]
	}
	if selected == nil {
		return nil, rechargeerrs.ErrNotPurchased
	}
	o := Order{Store: store, TransID: txID, UID: ctx.UID(), Info: OrderInfo{Purchase: selected.Purchase, Entitlement: grant}}
	if err := do.confirm(ctx, o); err != nil {
		return nil, err
	}
	return &grant, nil
}

func (do *RechargeDomain) confirm(ctx context.Context, o Order) error {
	if !o.Valid() {
		return rechargeerrs.ErrApiVerify
	}
	writeErr := do.repo.InsertIfAbsent(ctx, o)
	if writeErr != nil || ctx.Err() != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
	}
	stored, err := do.repo.Get(ctx, o.Store, o.TransID)
	if err != nil {
		return errors.Join(writeErr, err)
	}
	if !o.matches(stored) {
		return rechargeerrs.ErrConflict
	}
	return nil
}

// GetEntitlement reads the original grant even if the catalog has since changed.
func GetEntitlement(ctx Principal, repo OrderRepo, store pkg.Store, transID string) (Entitlement, error) {
	if err := startup.RejectMultiSID(); err != nil {
		return Entitlement{}, err
	}
	o, err := repo.Get(ctx, store, transID)
	if err != nil {
		return Entitlement{}, err
	}
	if o.UID != ctx.UID() || o.Store != store || o.TransID != transID || !o.Valid() {
		return Entitlement{}, rechargeerrs.ErrConflict
	}
	grant := o.Info.Entitlement
	grant.Prize = maps.Clone(grant.Prize)
	return grant, nil
}
