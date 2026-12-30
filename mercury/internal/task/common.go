package task

import (
	"log/slog"
	"math"
	"math/rand/v2"
	"reflect"
	"sync"

	climod "github.com/go-pantheon/roma/gen/api/client/module"
	clipkt "github.com/go-pantheon/roma/gen/api/client/packet"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/go-pantheon/roma/mercury/internal/core"
	"github.com/pkg/errors"
	"google.golang.org/protobuf/proto"
)

var _ Taskable = (*CommonTask)(nil)

type AssertFunc func(ctx core.Worker, cs, sc proto.Message) error

type CommonTask struct {
	T        Type
	Mod      climod.ModuleID
	Seq      int32
	ObjectID int64
	scType   reflect.Type

	// Workshop shares each task across workers. Only retries by the same user share an ID.
	createIDs sync.Map // UID -> room ID

	CS     proto.Message
	Assert AssertFunc
}

func NewCommonTask(t Type, mod climod.ModuleID, seq int32, scType reflect.Type, cs proto.Message, assert AssertFunc) *CommonTask {
	return &CommonTask{
		T:      t,
		Mod:    mod,
		Seq:    seq,
		scType: scType,
		CS:     cs,
		Assert: assert,
	}
}

func (t *CommonTask) Receive(ctx core.Worker, p *clipkt.Packet) (err error) {
	sc, err := t.UnmarshalSC(p)
	if err != nil {
		return
	}

	return t.CommonAssert(ctx, climod.ModuleID(p.Mod), p.Seq, t.CS, sc)
}

func (t *CommonTask) UnmarshalSC(p *clipkt.Packet) (sc proto.Message, err error) {
	sc = reflect.New(t.scType).Interface().(proto.Message)
	if err = proto.Unmarshal(p.Data, sc); err != nil {
		slog.Error("message unmarshal failed", "error", err, "type", t.scType)
		return nil, errors.Wrapf(err, "message unmarshal failed. %+v", t.scType)
	}

	return sc, nil
}

func (t *CommonTask) Type() Type {
	return t.T
}

func (t *CommonTask) CSPacket() *clipkt.Packet {
	if t.CS == nil {
		return &clipkt.Packet{
			Mod: int32(t.Mod),
			Seq: t.Seq,
		}
	}

	cs, err := proto.Marshal(t.CS)
	if err != nil {
		panic(errors.WithStack(err))
	}

	return &clipkt.Packet{
		Mod:  int32(t.Mod),
		Seq:  t.Seq,
		Data: cs,
	}
}

func (t *CommonTask) RouteID(ctx core.Worker) (int64, error) {
	switch t.Mod {
	case climod.ModuleID_Announcement:
		return 0, errors.New("announcement module is downlink-only")
	case climod.ModuleID_Guild:
		if t.ObjectID <= 0 {
			return 0, errors.Errorf("positive guild ID required for seq=%d", t.Seq)
		}
		return t.ObjectID, nil
	case climod.ModuleID_Room:
	default:
		return ctx.UID(), nil
	}
	if t.Seq == int32(cliseq.RoomSeq_RoomList) {
		return 0, nil
	}

	id := t.ObjectID
	if req, ok := t.CS.(interface{ GetRoomId() int64 }); ok && req.GetRoomId() != 0 {
		if id != 0 && id != req.GetRoomId() {
			return 0, errors.Errorf("room_id %d conflicts with route %d", req.GetRoomId(), id)
		}
		id = req.GetRoomId()
	}
	if id == 0 && t.Seq == int32(cliseq.RoomSeq_CreateRoom) {
		stored, _ := t.createIDs.LoadOrStore(ctx.UID(), 1+rand.Int64N(math.MaxInt64))
		id = stored.(int64)
	}
	if id <= 0 {
		return 0, errors.Errorf("positive room ID required for seq=%d", t.Seq)
	}
	return id, nil
}

func (t *CommonTask) CommonAssert(ctx core.Worker, mod climod.ModuleID, seq int32, cs, sc proto.Message) error {
	if t.Mod != mod || t.Seq != seq {
		return errors.Errorf("expect <%d-%d>, but got <%d-%d>", mod, seq, t.Mod, t.Seq)
	}

	scValue := reflect.ValueOf(sc)
	getMethod := scValue.MethodByName("GetCode")

	if !getMethod.IsValid() || getMethod.Type().NumIn() != 0 || getMethod.Type().NumOut() != 1 {
		return errors.Errorf("<%d-%d> invalid sc message", mod, seq)
	}

	results := getMethod.Call(nil)
	codeValue := results[0]

	if codeValue.Kind() != reflect.Int32 {
		return errors.Errorf("<%d-%d> invalid sc message", mod, seq)
	}

	if code := codeValue.Int(); code != 1 {
		return errors.Errorf("<%d-%d> failed. code=%d", mod, seq, code)
	}

	return t.Assert(ctx, cs, sc)
}
