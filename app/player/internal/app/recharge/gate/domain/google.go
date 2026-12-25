package domain

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/awa/go-iap/playstore"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/rechargeerrs"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"google.golang.org/protobuf/proto"
)

type googleReceipt struct {
	Json      string `json:"json"`
	Signature string `json:"signature"`
}

type googleReceiptJson struct {
	OrderId       string `json:"orderId"`
	PackageName   string `json:"packageName"`
	ProductId     string `json:"productId"`
	PurchaseTime  int64  `json:"purchaseTime"`
	PurchaseToken string `json:"purchaseToken"`
}

type googleCli struct {
	cli  playstore.IABProduct
	conf *conf.Recharge_Google
}

func newGoogleCli(c *conf.Recharge_Google) (*googleCli, error) {
	cli, err := playstore.New([]byte(c.GetJson()))
	if err != nil {
		return nil, err
	}
	return &googleCli{cli: cli, conf: proto.Clone(c).(*conf.Recharge_Google)}, nil
}

func (do *googleCli) verifyReceipt(ctx context.Context, receipt []byte, productID int64) ([]transaction, error) {
	var gr googleReceipt
	if err := json.Unmarshal(receipt, &gr); err != nil {
		return nil, rechargeerrs.ErrUnmarshal
	}
	valid, err := playstore.VerifySignature(do.conf.GetPubKey(), []byte(gr.Json), gr.Signature)
	if err != nil || !valid {
		return nil, rechargeerrs.ErrSignature
	}
	var signed googleReceiptJson
	if err := json.Unmarshal([]byte(gr.Json), &signed); err != nil {
		return nil, rechargeerrs.ErrUnmarshal
	}
	if signed.ProductId != strconv.FormatInt(productID, 10) {
		return nil, rechargeerrs.ErrProductId
	}
	if signed.PackageName == "" || signed.PackageName != do.conf.PackageName {
		return nil, rechargeerrs.ErrPackageName
	}
	if strings.TrimSpace(signed.OrderId) == "" || strings.TrimSpace(signed.PurchaseToken) == "" {
		return nil, rechargeerrs.ErrApiVerify
	}
	ctx, cancel := context.WithTimeout(ctx, ttl)
	defer cancel()
	p, err := do.cli.VerifyProduct(ctx, signed.PackageName, signed.ProductId, signed.PurchaseToken)
	if err != nil || p == nil || p.OrderId != signed.OrderId || p.PurchaseTimeMillis <= 0 ||
		(signed.PurchaseTime != 0 && p.PurchaseTimeMillis != signed.PurchaseTime) ||
		(p.ProductId != "" && p.ProductId != signed.ProductId) || (p.PurchaseToken != "" && p.PurchaseToken != signed.PurchaseToken) {
		return nil, rechargeerrs.ErrApiVerify
	}
	if p.PurchaseState != 0 || p.PurchaseType != nil || (p.Quantity != 0 && p.Quantity != 1) {
		return nil, rechargeerrs.ErrNotPurchased
	}
	return []transaction{{id: p.OrderId, Purchase: Purchase{App: signed.PackageName, ProductID: signed.ProductId,
		Token: signed.PurchaseToken, PurchasedMS: p.PurchaseTimeMillis}}}, nil
}
