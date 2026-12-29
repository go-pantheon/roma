package object

import (
	"strconv"
	"time"

	"github.com/go-pantheon/fabrica-util/errors"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/userregister"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/go-pantheon/roma/pkg/zerrors"
	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/protobuf/proto"
)

const (
	ModuleKey = life.ModuleKey("storage")
)

func init() {
	userregister.Register(ModuleKey, NewStorage)
}

var _ life.Module = (*Storage)(nil)

type Storage struct {
	Items         map[int64]*ItemInfo
	Packs         map[int64]*PackInfo
	RecoveryInfos map[int64]*RecoveryInfo
}

func NewStorage() life.Module {
	o := &Storage{
		Items:         make(map[int64]*ItemInfo, 128),
		Packs:         make(map[int64]*PackInfo, 128),
		RecoveryInfos: make(map[int64]*RecoveryInfo, 128),
	}

	return o
}

func (o *Storage) IsLifeModule() {}

func (o *Storage) EncodeServer() proto.Message {
	p := dbv1.UserStorageProtoPool.Get()

	p.Items = make(map[int64]uint64, len(o.Items))
	p.Packs = make(map[int64]uint64, len(o.Items))
	p.RecoveryInfos = make(map[int64]*dbv1.ItemRecoveryInfoProto, len(o.Items))

	for _, item := range o.Items {
		p.Items[item.Data().Id()] = item.Amount()
	}

	for _, pack := range o.Packs {
		p.Packs[pack.Data().Id()] = pack.Amount()
	}

	for _, info := range o.RecoveryInfos {
		pr := dbv1.ItemRecoveryInfoProtoPool.Get()
		p.RecoveryInfos[info.Id] = info.encodeServer(pr)
	}

	return p
}

// ValidateItemBalances requires an integer in the original BSON for every
// decoded balance. The driver also accepts case aliases and coerces null and false to zero.
func ValidateItemBalances(items bson.RawValue, decoded map[int64]uint64) error {
	if items.Type == 0 && len(decoded) == 0 {
		return nil
	}
	doc, ok := items.DocumentOK()
	if !ok {
		return errors.New("invalid storage items")
	}
	entries, err := doc.Elements()
	if err != nil {
		return err
	}
	if len(entries) != len(decoded) {
		return errors.New("storage item count mismatch")
	}
	for _, entry := range entries {
		v := entry.Value()
		if v.Type != bson.TypeInt32 && v.Type != bson.TypeInt64 {
			return errors.Errorf("invalid storage balance for item %q", entry.Key())
		}
		id, err := strconv.ParseInt(entry.Key(), 10, 64)
		count, exists := decoded[id]
		if err != nil || !exists || v.AsInt64() < 0 || uint64(v.AsInt64()) != count {
			return errors.Errorf("invalid storage balance for item %q", entry.Key())
		}
	}
	return nil
}

func (o *Storage) DecodeServer(p proto.Message) error {
	if p == nil {
		return errors.New("storage decode server nil")
	}

	op, ok := p.(*dbv1.UserStorageProto)
	if !ok {
		return errors.Errorf("storage decode server invalid type: %T", p)
	}

	// A depleted balance can still own a recovery timer.
	for id, count := range op.Items {
		data := gamedata.GetResourceItemData(id)
		if data == nil {
			return errors.Wrapf(zerrors.ErrGameDataNotFound, "decode item info: itemID=%d", id)
		}
		o.Items[id] = NewItemInfo(data, count)
	}

	for id, count := range op.Packs {
		if info, err := gamedata.TryNewPackPrize(id, count); err != nil {
			return errors.Wrap(err, "decode pack info")
		} else {
			o.Packs[info.Data().Id()] = NewPackInfo(info.Data(), count)
		}
	}

	for _, pr := range op.RecoveryInfos {
		if info, err := decodeRecoveryInfo(pr, o.Items); err != nil {
			return errors.Wrap(err, "decode recoverable item")
		} else {
			o.RecoveryInfos[info.Id] = info
		}
	}

	return nil
}

func (o *Storage) EncodeClient() *climsg.UserStorageProto {
	p := &climsg.UserStorageProto{
		Items:         make(map[int64]uint64, len(o.Items)),
		Packs:         make(map[int64]uint64, len(o.Items)),
		RecoveryInfos: make(map[int64]*climsg.ItemRecoveryInfoProto, len(o.Items)),
	}

	for _, item := range o.Items {
		p.Items[item.Data().Id()] = item.Amount()
	}

	for _, pack := range o.Packs {
		p.Packs[pack.Data().Id()] = pack.Amount()
	}

	for _, info := range o.RecoveryInfos {
		info.EncodeClient(p)
	}

	return p
}

func (o *Storage) AddItem(d *gamedata.ResourceItemData, amount uint64) (err error) {
	return o.AddItemAt(d, amount, time.Now())
}

func (o *Storage) AddItemAt(d *gamedata.ResourceItemData, amount uint64, now time.Time) (err error) {
	if d == nil {
		err = errors.Wrapf(zerrors.ErrGameDataNotFound, "Data=ResourceItemData")
		return
	}

	if amount == 0 {
		err = errors.Wrapf(zerrors.ErrEmptyPrize, "Data=ResourceItemData id=%d, amount=%d", d.Id(), amount)
		return
	}

	item := o.Items[d.Id()]
	if item == nil {
		item = NewItemInfo(d, 0)
		o.Items[d.Id()] = item
		if d.Type == gamedata.ItemTypeRecovery {
			o.RecoveryInfos[d.Id()] = newRecoveryInfo(d, now)
		}
	}
	item.Add(amount)

	return nil
}

func (o *Storage) SubItem(d *gamedata.ResourceItemData, amount uint64) (err error) {
	if d == nil {
		return errors.Wrapf(zerrors.ErrGameDataNotFound, "Data=ResourceItemData")
	}

	if amount == 0 {
		return errors.Wrapf(zerrors.ErrEmptyPrize, "Data=ResourceItemData id=%d, amount=%d", d.Id(), amount)
	}

	item := o.Items[d.Id()]
	if item == nil {
		return errors.Wrapf(zerrors.ErrGameDataNotFound, "Data=ResourceItemData id=%d", d.Id())
	}

	if item.Amount() < amount {
		return errors.Wrapf(zerrors.ErrCostInsufficient, "Data=ResourceItemData id=%d, amount=%d", d.Id(), amount)
	}

	item.Sub(amount)

	if item.Amount() == 0 {
		switch item.Data().Type {
		case gamedata.ItemTypeRechargeCurrency, gamedata.ItemTypeGameCurrency, gamedata.ItemTypeRecovery:
		default:
			delete(o.Items, d.Id())
		}
	}

	return nil
}

func (o *Storage) AddPack(d *gamedata.ResourcePackData, amount uint64) (err error) {
	if d == nil {
		err = errors.Wrapf(zerrors.ErrGameDataNotFound, "Data=ResourcePackData")
		return
	}

	if amount == 0 {
		err = errors.Wrapf(zerrors.ErrEmptyPrize, "Data=ResourcePackData id=%d, amount=%d", d.Id(), amount)
		return
	}

	pack := o.Packs[d.Id()]
	if pack == nil {
		pack = NewPackInfo(d, 0)
		o.Packs[d.Id()] = pack
	}
	pack.Add(amount)

	return
}

func (o *Storage) SubPack(d *gamedata.ResourcePackData, amount uint64) (err error) {
	if d == nil {
		err = errors.Wrapf(zerrors.ErrGameDataNotFound, "Data=ResourcePackData")
		return
	}

	if amount == 0 {
		err = errors.Wrapf(zerrors.ErrEmptyPrize, "Data=ResourcePackData id=%d, amount=%d", d.Id(), amount)
		return
	}

	pack := o.Packs[d.Id()]
	if pack == nil {
		err = errors.Wrapf(zerrors.ErrGameDataNotFound, "Data=ResourcePackData id=%d", d.Id())
		return
	}

	if pack.Amount() < amount {
		err = errors.Wrapf(zerrors.ErrCostInsufficient, "Data=ResourcePackData id=%d, amount=%d", d.Id(), amount)
		return
	}

	pack.Sub(amount)

	if pack.Amount() == 0 {
		delete(o.Packs, d.Id())
	}

	return
}
