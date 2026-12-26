package prepare

import (
	"context"
	"errors"
	"strconv"
	"time"

	msg "github.com/go-pantheon/roma/gen/api/client/message"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/go-pantheon/roma/tools/formal/client"
	"github.com/go-pantheon/roma/tools/formal/workload"
	"google.golang.org/protobuf/proto"
)

const roomType int64 = 4

type session interface {
	UID() int64
	Login(context.Context, bool) error
	Room(context.Context, int64, seq.RoomSeq, proto.Message, proto.Message) error
	Close() error
}

func openStage(err error) string {
	e, ok := errors.AsType[*client.AccountError](err)
	if !ok {
		return "connect"
	}
	switch e.Step {
	case "register", "refresh", "token":
		return e.Step
	case "login":
		return "account.login"
	default:
		return "account"
	}
}

func (b *Batch) create(ctx context.Context, r workload.Room, seen map[int64]bool) (receipt Receipt, err error) {
	uid, s, err := b.open(ctx, r.Owner)
	if err != nil {
		return Receipt{}, failure(openStage(err), uid, err)
	}
	if s == nil {
		return Receipt{}, failure("connect", uid, client.ErrOutcomeUnknown)
	}
	defer func() {
		if closeErr := s.Close(); closeErr != nil && err == nil {
			err = failure("close", uid, closeErr)
		}
	}()
	if uid <= 0 || s.UID() != uid || seen[uid] {
		return Receipt{}, failure("identity", uid, client.ErrMismatch)
	}
	seen[uid] = true
	if err = ctx.Err(); err == nil {
		err = s.Login(ctx, false)
	}
	if err != nil {
		return Receipt{}, failure("login", uid, err)
	}
	view, err := createRoom(ctx, s, r.ID, uid)
	if err != nil {
		return Receipt{}, failure("create", uid, err)
	}
	if err = detail(ctx, s, view); err != nil {
		return Receipt{}, failure("detail", uid, err)
	}
	return Receipt{RoomID: r.ID, OwnerUID: uid, RoomType: roomType, CreatedAt: view.Basic.CreatedAt, Version: 1, Open: true, SoleOwner: true, Directory: true}, nil
}

func createRoom(ctx context.Context, s session, id, uid int64) (*msg.RoomProto, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := new(msg.SCCreateRoom)
	if err := s.Room(ctx, id, seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: roomType}, out); err != nil {
		return nil, err
	}
	switch out.Code {
	case msg.SCCreateRoom_Succeeded:
	case msg.SCCreateRoom_ErrRoomTypeInvalid, msg.SCCreateRoom_ErrAlreadyInRoom:
		return nil, client.ErrRejected
	default:
		return nil, client.ErrOutcomeUnknown
	}
	stamp := out.Room.GetBasic().GetCreatedAt()
	now := time.Now().Unix()
	user := &msg.UserBasicProto{Id: strconv.FormatInt(uid, 10)}
	want := &msg.RoomProto{
		Basic:   &msg.RoomBasicProto{Id: id, RoomType: roomType, Creator: user, CreatedAt: stamp},
		Members: map[int64]*msg.RoomMemberProto{uid: {User: user, JoinedAt: stamp}},
	}
	if stamp <= 0 || stamp < now-5 || stamp > now+5 || !proto.Equal(out.Room, want) {
		return nil, client.ErrMismatch
	}
	return want, nil
}

func detail(ctx context.Context, s session, want *msg.RoomProto) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id := want.Basic.Id
	out := new(msg.SCRoomDetail)
	if err := s.Room(ctx, id, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{RoomId: id}, out); err != nil {
		return err
	}
	if out.Code == msg.SCRoomDetail_ErrUnspecified {
		return client.ErrOutcomeUnknown
	}
	if out.Code != msg.SCRoomDetail_Succeeded || !proto.Equal(out.Room, want) {
		return client.ErrMismatch
	}
	return nil
}
