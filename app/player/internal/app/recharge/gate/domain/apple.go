package domain

import (
	"context"
	"fmt"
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

func (do *appleCli) verifyReceipt(ctx context.Context, receipt []byte, productID int64, txID string) ([]transaction, error) {
	if strings.TrimSpace(txID) == "" {
		return nil, rechargeerrs.ErrApiVerify
	}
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
	var selected transaction
	for _, items := range [][]appstore.InApp{resp.Receipt.InApp, resp.LatestReceiptInfo} {
		for _, item := range items {
			if item.TransactionID != txID {
				continue
			}
			if item.ProductID != sku {
				return nil, rechargeerrs.ErrProductId
			}
			ms, err := strconv.ParseInt(item.PurchaseDateMS, 10, 64)
			if err != nil || ms <= 0 {
				return nil, rechargeerrs.ErrApiVerify
			}
			if item.InAppOwnershipType != "PURCHASED" || item.CancellationDate != (appstore.CancellationDate{}) || item.CancellationReason != "" ||
				(item.Quantity != "" && item.Quantity != "1") || item.ExpiresDateMS != "" || item.IsTrialPeriod == "true" {
				return nil, rechargeerrs.ErrNotPurchased
			}
			p := Purchase{App: app, ProductID: sku, Token: req.ReceiptData, PurchasedMS: ms}
			if selected.id != "" && selected.Purchase != p {
				return nil, rechargeerrs.ErrConflict
			}
			selected = transaction{id: txID, Purchase: p}
		}
	}
	if selected.id == "" {
		return nil, rechargeerrs.ErrNotPurchased
	}
	return []transaction{selected}, nil
}
