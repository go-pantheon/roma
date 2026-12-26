package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"time"

	msg "github.com/go-pantheon/roma/gen/api/client/message"
	seq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/go-pantheon/roma/tools/formal/client"
	"google.golang.org/protobuf/proto"
)

type seedSession interface {
	UID() int64
	Login(context.Context, bool) error
	Room(context.Context, int64, seq.RoomSeq, proto.Message, proto.Message) error
	Close() error
}

type seedOpener func(context.Context, config) (seedSession, error)

func openSeed(ctx context.Context, cfg config) (seedSession, error) {
	keys, err := client.LoadCredentials()
	if err != nil {
		return nil, errNotReady
	}
	account, err := client.Register(ctx, cfg.color)
	if err != nil {
		return nil, err
	}
	return client.Connect(ctx, client.GateA, account, keys, cfg.serverID)
}

type seedReceipt struct {
	Result string `json:"result"`
	Room   int64  `json:"room,omitempty"`
	Owner  int64  `json:"owner,omitempty"`
}

func executeSeed(ctx context.Context, args []string, output io.Writer, open seedOpener) int {
	receipt, err := runSeed(ctx, args, open)
	result, code := outcome(err)
	if err != nil {
		receipt = seedReceipt{Result: result}
	}
	if json.NewEncoder(output).Encode(receipt) != nil && code == 0 {
		return 2
	}
	return code
}

func parseSeed(args []string) (config, bool) {
	// Require four distinct flag/value pairs and a canonical decimal room ID.
	// flag.Int64Var alone accepts repeated flags and octal IDs.
	if len(args) != 8 {
		return config{}, false
	}
	values := make(map[string]string, 4)
	for pair := range slices.Chunk(args, 2) {
		values[pair[0]] = pair[1]
	}
	cfg, ok := parse(args)
	return cfg, ok && values["-room-id"] == strconv.FormatInt(cfg.roomID, 10) &&
		values["-room-type"] == "4" && values["-server-id"] == "1" && values["-color"] == "local"
}

func runSeed(ctx context.Context, args []string, open seedOpener) (seedReceipt, error) {
	cfg, ok := parseSeed(args)
	if !ok {
		return seedReceipt{}, errNotReady
	}
	if err := ctx.Err(); err != nil {
		return seedReceipt{}, err
	}
	s, err := open(ctx, cfg)
	if err != nil {
		return seedReceipt{}, err
	}
	owner := s.UID()
	err = createControl(ctx, s, cfg, owner)
	if err = errors.Join(err, s.Close(), ctx.Err()); err != nil {
		return seedReceipt{}, err
	}
	return seedReceipt{Result: "SEEDED", Room: cfg.roomID, Owner: owner}, nil
}

// Leave the room open for the independent witness. A lost reply ends the run.
func createControl(ctx context.Context, s seedSession, cfg config, owner int64) error {
	if owner <= 0 {
		return client.ErrMismatch
	}
	if err := s.Login(ctx, false); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	created := new(msg.SCCreateRoom)
	if err := s.Room(ctx, cfg.roomID, seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: cfg.kind}, created); err != nil {
		return err
	}
	if created.Code != msg.SCCreateRoom_Succeeded {
		return client.ErrRejected
	}
	stamp := created.Room.GetBasic().GetCreatedAt()
	now := time.Now().Unix()
	user := &msg.UserBasicProto{Id: strconv.FormatInt(owner, 10)}
	want := &msg.RoomProto{
		Basic:   &msg.RoomBasicProto{Id: cfg.roomID, RoomType: cfg.kind, Creator: user, CreatedAt: stamp},
		Members: map[int64]*msg.RoomMemberProto{owner: {User: user, JoinedAt: stamp}},
	}
	if stamp < now-5 || stamp > now+5 || !proto.Equal(created.Room, want) {
		return client.ErrMismatch
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	detail := new(msg.SCRoomDetail)
	if err := s.Room(ctx, cfg.roomID, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{RoomId: cfg.roomID}, detail); err != nil {
		return err
	}
	if detail.Code != msg.SCRoomDetail_Succeeded || !proto.Equal(detail.Room, want) {
		return client.ErrMismatch
	}
	return nil
}
