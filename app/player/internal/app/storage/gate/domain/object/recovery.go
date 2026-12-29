package object

import (
	"math"
	"time"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/fabrica-util/xtime"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/util/maths/u64"
	"github.com/pkg/errors"
)

// RecoveryInfo Auto Recoverable Item Info
type RecoveryInfo struct {
	Id            int64
	max           uint64
	updatedAt     time.Time // last updated time
	recoverPerSec float64   // recover per second
}

func newRecoveryInfo(d *gamedata.ResourceItemData, ctime time.Time) *RecoveryInfo {
	item := &RecoveryInfo{
		Id:            d.Id(),
		recoverPerSec: d.RecoverPerSec,
		updatedAt:     ctime,
		max:           d.Max(),
	}

	return item
}

func decodeRecoveryInfo(p *dbv1.ItemRecoveryInfoProto, items map[int64]*ItemInfo) (*RecoveryInfo, error) {
	if p == nil {
		return nil, errors.Wrapf(xerrors.ErrDBProtoDecode, "ItemRecoveryInfoProto is nil")
	}

	item := items[p.DataId]
	if item == nil {
		return nil, errors.Wrapf(xerrors.ErrDBProtoDecode, "item not found. dataId=%d", p.DataId)
	}

	o := newRecoveryInfo(item.Data(), xtime.Time(p.UpdatedAt))

	return o, nil
}

// PreviewRecover previews recovery without a pre-existing balance.
func (o *RecoveryInfo) PreviewRecover(ctime time.Time) (uint64, bool) {
	amount, _, touch := o.PreviewBalance(ctime, 0)
	return amount, touch
}

// PreviewBalance returns the grant and its next checkpoint without modifying the timer.
func (o *RecoveryInfo) PreviewBalance(ctime time.Time, balance uint64) (uint64, time.Time, bool) {
	if o.updatedAt.IsZero() {
		return 0, ctime, true
	}
	if o.max == 0 {
		return 0, o.updatedAt, false
	}

	// Use the same second precision as the stored checkpoint, even before reload.
	if period := o.wholePeriod(); period != 0 {
		now, start := ctime.Unix(), o.updatedAt.Unix()
		if now <= start {
			return 0, o.updatedAt, false
		}
		elapsed := uint64(now) - uint64(start)
		count := elapsed / period
		if count == 0 {
			return 0, o.updatedAt, false
		}
		// Keep due grants on the normal validation path. ItemInfo.Add caps the balance.
		if balance >= o.max || count >= o.max-balance {
			return min(count, o.max), ctime, true
		}
		return count, time.Unix(now-int64(elapsed%period), 0), true
	}

	seconds := int64(ctime.Sub(o.updatedAt).Seconds())
	if seconds <= 0 {
		return 0, o.updatedAt, false
	}

	raw := float64(seconds) * o.recoverPerSec
	if raw < 1 {
		return 0, o.updatedAt, false
	}

	if raw >= float64(o.max) {
		return o.max, ctime, true
	}

	toAdd := u64.Min(uint64(raw), o.max)
	if toAdd == 0 {
		return 0, o.updatedAt, false
	}

	return toAdd, ctime, true
}

func (o *RecoveryInfo) wholePeriod() uint64 {
	p := 1 / o.recoverPerSec
	if p >= 1 && p < math.MaxInt64 && p == math.Trunc(p) {
		return uint64(p)
	}
	return 0
}

// StartAfterSpend discards time spent at or above capacity without rewinding the clock.
func (o *RecoveryInfo) StartAfterSpend(ctime time.Time, before uint64) {
	if before >= o.max && o.wholePeriod() != 0 && ctime.After(o.updatedAt) {
		o.updatedAt = ctime
	}
}

// CommitRecover advances updatedAt to ctime after recovery preparation succeeds.
func (o *RecoveryInfo) CommitRecover(ctime time.Time) {
	o.updatedAt = ctime
}

// Recover calculate the new count based on the current time and the recover per second
func (o *RecoveryInfo) Recover(ctime time.Time) (toAdd uint64) {
	toAdd, next, touch := o.PreviewBalance(ctime, 0)
	if touch {
		o.CommitRecover(next)
	}

	return toAdd
}

func (o *RecoveryInfo) encodeServer(p *dbv1.ItemRecoveryInfoProto) *dbv1.ItemRecoveryInfoProto {
	p.DataId = o.Id
	p.UpdatedAt = o.updatedAt.Unix()

	return p
}

func (o *RecoveryInfo) EncodeClient(storage *climsg.UserStorageProto) {
	p := &climsg.ItemRecoveryInfoProto{
		DataId:        o.Id,
		Max:           int64(o.max),
		RecoverPerSec: float32(o.recoverPerSec),
		UpdatedAt:     o.updatedAt.Unix(),
	}
	storage.RecoveryInfos[o.Id] = p
}
