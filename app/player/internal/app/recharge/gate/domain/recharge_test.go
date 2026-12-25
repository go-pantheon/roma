package domain

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/awa/go-iap/appstore"
	"github.com/awa/go-iap/playstore"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/gate/rechargeerrs"
	"github.com/go-pantheon/roma/app/player/internal/app/recharge/pkg"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/androidpublisher/v3"
)

var loadCatalog = sync.OnceFunc(func() { gamedata.Load("../../../../../../../gen/gamedata/json") })

// User and Changed deliberately panic if verification touches the player projection.
type session struct {
	core.Context
	uid int64
}

func (s session) UID() int64                { return s.uid }
func (session) Deadline() (time.Time, bool) { return time.Time{}, false }
func (session) Done() <-chan struct{}       { return nil }
func (session) Err() error                  { return nil }
func (session) Value(any) any               { return nil }

type orders struct {
	rows       map[string]Order
	fail, lost string
}

func (r *orders) InsertIfAbsent(_ context.Context, o Order) error {
	if r.fail == o.TransID {
		return context.DeadlineExceeded
	}
	if _, ok := r.rows[o.TransID]; !ok {
		r.rows[o.TransID] = o
	}
	if r.lost == o.TransID {
		return context.DeadlineExceeded
	}
	return nil
}
func (r *orders) Get(ctx context.Context, _ pkg.Store, id string) (Order, error) {
	if err := ctx.Err(); err != nil {
		return Order{}, err
	}
	o, ok := r.rows[id]
	if !ok {
		return Order{}, rechargeerrs.ErrNotFound
	}
	return o, nil
}

type appleAPI struct {
	appstore.IAPClient
	response appstore.IAPResponse
}

func (a *appleAPI) Verify(_ context.Context, _ appstore.IAPRequest, out any) error {
	*out.(*appstore.IAPResponse) = a.response
	return nil
}

func TestAppleMultipleTransactions(t *testing.T) {
	t.Parallel()
	loadCatalog()
	a := appstore.InApp{ProductID: "game.1", TransactionID: "a", InAppOwnershipType: "PURCHASED", Quantity: "1"}
	a.PurchaseDateMS = "1700000000123"
	b := a
	b.TransactionID = "b"
	api := &appleAPI{response: appstore.IAPResponse{Environment: appstore.Production, Receipt: appstore.Receipt{BundleID: "game", InApp: []appstore.InApp{a}}, LatestReceiptInfo: []appstore.InApp{a, b}}}
	repo := &orders{rows: map[string]Order{}, fail: "b"}
	d := &RechargeDomain{repo: repo, apple: &appleCli{cli: api, conf: &conf.Recharge_Apple{BundleId: "game"}}}
	arg := &climsg.RechargeParamProto{ProductId: 1, Store: string(pkg.StoreApple), Payload: []byte("receipt")}
	ctx := session{uid: 42}
	_, err := d.VerifyRecharge(ctx, arg, 1, "missing")
	require.ErrorIs(t, err, rechargeerrs.ErrNotPurchased)
	require.Empty(t, repo.rows)
	result, err := d.VerifyRecharge(ctx, arg, 1, "b")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, result)
	require.Empty(t, repo.rows)
	repo.fail = ""
	repo.lost = "b"
	result, err = d.VerifyRecharge(ctx, arg, 1, "b")
	require.NoError(t, err)
	require.Equal(t, int64(99), result.Cents)
	require.NotContains(t, repo.rows, "a")
	_, err = d.VerifyRecharge(ctx, arg, 1, "a")
	require.NoError(t, err)
	got, err := GetEntitlement(ctx, repo, pkg.StoreApple, "b")
	require.NoError(t, err)
	require.Equal(t, *result, got)
	_, err = GetEntitlement(session{uid: 43}, repo, pkg.StoreApple, "b")
	require.ErrorIs(t, err, rechargeerrs.ErrConflict)
	require.Len(t, repo.rows, 2)
	for _, o := range repo.rows {
		require.Equal(t, int64(42), o.UID)
		require.Equal(t, int64(99), o.Info.Entitlement.Cents)
		require.Equal(t, uint64(1000), o.Info.Entitlement.Prize[1])
	}
	arg.Payload = []byte("refreshed")
	again, err := d.VerifyRecharge(ctx, arg, 1, "b")
	require.NoError(t, err)
	require.Equal(t, result, again)
	_, err = d.VerifyRecharge(session{uid: 43}, arg, 1, "b")
	require.ErrorIs(t, err, rechargeerrs.ErrConflict)
	api.response.LatestReceiptInfo[0].CancellationDateMS = "1700000000999"
	_, err = d.VerifyRecharge(ctx, arg, 1, "a")
	require.ErrorIs(t, err, rechargeerrs.ErrNotPurchased)
	again, err = d.VerifyRecharge(ctx, arg, 1, "b")
	require.NoError(t, err)
	require.Equal(t, result, again)
	api.response.Environment = appstore.Sandbox
	api.response.LatestReceiptInfo = []appstore.InApp{b}
	_, err = d.VerifyRecharge(ctx, arg, 1, "b")
	require.ErrorIs(t, err, rechargeerrs.ErrApiVerify)
}

func TestAppleSelectedTransaction(t *testing.T) {
	t.Parallel()
	loadCatalog()
	b := appstore.InApp{ProductID: "game.1", TransactionID: "b", InAppOwnershipType: "PURCHASED", Quantity: "1"}
	b.PurchaseDateMS = "1700000000123"
	cancelled := b
	cancelled.CancellationDateMS = "1700000000999"
	a := cancelled
	a.TransactionID = "a"
	otherSKU := b
	otherSKU.ProductID = "game.2"
	otherTime := b
	otherTime.PurchaseDateMS = "1700000000124"

	for _, tc := range []struct {
		name          string
		inApp, latest appstore.InApp
		wantErr       error
	}{
		{"cancelled unrelated in app", a, b, nil},
		{"cancelled unrelated latest", b, a, nil},
		{"matching duplicates", b, b, nil},
		{"cancelled in app", cancelled, b, rechargeerrs.ErrNotPurchased},
		{"cancelled latest", b, cancelled, rechargeerrs.ErrNotPurchased},
		{"different purchase time", b, otherTime, rechargeerrs.ErrConflict},
		{"different SKU in app", otherSKU, b, rechargeerrs.ErrProductId},
		{"different SKU latest", b, otherSKU, rechargeerrs.ErrProductId},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			api := &appleAPI{response: appstore.IAPResponse{
				Environment:       appstore.Production,
				Receipt:           appstore.Receipt{BundleID: "game", InApp: []appstore.InApp{tc.inApp}},
				LatestReceiptInfo: []appstore.InApp{tc.latest},
			}}
			repo := &orders{rows: map[string]Order{}}
			d := &RechargeDomain{repo: repo, apple: &appleCli{cli: api, conf: &conf.Recharge_Apple{BundleId: "game"}}}
			arg := &climsg.RechargeParamProto{ProductId: 1, Store: string(pkg.StoreApple), Payload: []byte("receipt")}
			grant, err := d.VerifyRecharge(session{uid: 42}, arg, 1, "b")
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				require.Nil(t, grant)
				require.Empty(t, repo.rows)
				return
			}
			require.NoError(t, err)
			require.Len(t, repo.rows, 1)
			require.Equal(t, "b", repo.rows["b"].TransID)
			require.Equal(t, repo.rows["b"].Info.Entitlement, *grant)
		})
	}
}

type googleAPI struct {
	playstore.IABProduct
	purchase *androidpublisher.ProductPurchase
}

func (a *googleAPI) VerifyProduct(context.Context, string, string, string) (*androidpublisher.ProductPurchase, error) {
	return a.purchase, nil
}
func TestGoogleVerifiedOrder(t *testing.T) {
	t.Parallel()
	loadCatalog()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	pub, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	require.NoError(t, err)
	raw := []byte(`{"orderId":"order","packageName":"game","productId":"1","purchaseToken":"token","purchaseTime":1700000000123}`)
	h := crypto.SHA1.New()
	_, err = h.Write(raw)
	require.NoError(t, err)
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA1, h.Sum(nil))
	require.NoError(t, err)
	payload, err := json.Marshal(googleReceipt{Json: string(raw), Signature: base64.StdEncoding.EncodeToString(sig)})
	require.NoError(t, err)
	repo := &orders{rows: map[string]Order{}, fail: "order"}
	api := &googleAPI{purchase: &androidpublisher.ProductPurchase{OrderId: "other", PurchaseTimeMillis: 1700000000123}}
	d := &RechargeDomain{repo: repo, google: &googleCli{cli: api, conf: &conf.Recharge_Google{PackageName: "game", PubKey: base64.StdEncoding.EncodeToString(pub)}}}
	arg := &climsg.RechargeParamProto{ProductId: 1, Store: string(pkg.StoreGoogle), Payload: payload}
	ctx := session{uid: 42}
	_, err = d.VerifyRecharge(ctx, arg, 1, "order")
	require.Error(t, err)
	require.Empty(t, repo.rows)
	api.purchase.OrderId = "order"
	result, err := d.VerifyRecharge(ctx, arg, 1, "order")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, result)
	repo.fail = ""
	result, err = d.VerifyRecharge(ctx, arg, 1, "order")
	require.NoError(t, err)
	require.Equal(t, repo.rows["order"].Info.Entitlement, *result)
	old := repo.rows["order"]
	old.Info.Entitlement.Cents++
	repo.rows["order"] = old
	_, err = d.VerifyRecharge(ctx, arg, 1, "order")
	require.ErrorIs(t, err, rechargeerrs.ErrConflict)
	_, err = d.VerifyRecharge(ctx, arg, 2, "order")
	require.ErrorIs(t, err, rechargeerrs.ErrProductId)
	require.Len(t, repo.rows, 1)
}
