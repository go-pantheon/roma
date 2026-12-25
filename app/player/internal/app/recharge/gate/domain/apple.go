package domain

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/awa/go-iap/appstore"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/rechargeerrs"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"google.golang.org/protobuf/proto"
)

type appleCli struct {
	cli  appstore.IAPClient
	conf *conf.Recharge_Apple
}

func newAppleCli(c *conf.Recharge_Apple) *appleCli {
	return &appleCli{cli: appstore.New(), conf: proto.Clone(c).(*conf.Recharge_Apple)}
}

func (do *appleCli) verifyReceipt(ctx context.Context, receipt []byte, productID int64) ([]transaction, error) {
	ctx, cancel := context.WithTimeout(ctx, ttl)
	defer cancel()
	req := appstore.IAPRequest{ReceiptData: string(receipt)}
	var resp appstore.IAPResponse
	if err := do.cli.Verify(ctx, req, &resp); err != nil || resp.Status != 0 || resp.Environment != appstore.Production {
		return nil, rechargeerrs.ErrApiVerify
	}
	app := do.conf.GetBundleId()
	if app == "" || resp.Receipt.BundleID != app {
		return nil, rechargeerrs.ErrPackageName
	}
	sku := fmt.Sprintf("%s.%d", app, productID)
	unique := make(map[string]Purchase)
	for _, items := range [][]appstore.InApp{resp.Receipt.InApp, resp.LatestReceiptInfo} {
		for _, item := range items {
			if item.ProductID != sku {
				continue
			}
			ms, err := strconv.ParseInt(item.PurchaseDateMS, 10, 64)
			if err != nil || ms <= 0 || strings.TrimSpace(item.TransactionID) == "" {
				return nil, rechargeerrs.ErrApiVerify
			}
			if item.InAppOwnershipType != "PURCHASED" || item.CancellationDate != (appstore.CancellationDate{}) || item.CancellationReason != "" ||
				(item.Quantity != "" && item.Quantity != "1") || item.ExpiresDateMS != "" || item.IsTrialPeriod == "true" {
				return nil, rechargeerrs.ErrNotPurchased
			}
			p := Purchase{App: app, ProductID: sku, Token: req.ReceiptData, PurchasedMS: ms}
			if prev, ok := unique[item.TransactionID]; ok && prev != p {
				return nil, rechargeerrs.ErrConflict
			}
			unique[item.TransactionID] = p
		}
	}
	if len(unique) == 0 {
		return nil, rechargeerrs.ErrProductId
	}
	txs := make([]transaction, 0, len(unique))
	for _, id := range slices.Sorted(maps.Keys(unique)) {
		txs = append(txs, transaction{id: id, Purchase: unique[id]})
	}
	return txs, nil
}
