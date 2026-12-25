package task_test

import (
	"testing"

	msg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/mercury/gen/task/room"
	"github.com/go-pantheon/roma/mercury/internal/core"
	"github.com/stretchr/testify/require"
)

type user struct{ core.Worker }

func (user) UID() int64 { return 42 }

func TestRoomTarget(t *testing.T) {
	t.Parallel()
	join := room.NewRequestToJoinRoomTask(&msg.CSRequestToJoinRoom{RoomId: 77}, nil)
	id, err := join.RouteID(user{})
	require.NoError(t, err)
	require.EqualValues(t, 77, id)
	invite := room.NewInviteToJoinRoomTask(&msg.CSInviteToJoinRoom{UserId: 99}, nil)
	_, err = invite.RouteID(user{})
	require.Error(t, err)
	invite.ObjectID = 77
	id, err = invite.RouteID(user{})
	require.NoError(t, err)
	require.EqualValues(t, 77, id)
}
