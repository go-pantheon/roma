package system

import (
	"testing"

	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	climod "github.com/go-pantheon/roma/gen/api/client/module"
	clipkt "github.com/go-pantheon/roma/gen/api/client/packet"
	cliseq "github.com/go-pantheon/roma/gen/api/client/sequence"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestAssertHeartbeatRejectsInvalidAndNonSucceeded(t *testing.T) {
	t.Parallel()
	var typedNil *climsg.SCHeartbeat

	for _, tc := range []struct {
		name string
		sc   proto.Message
	}{
		{"nil_interface", nil},
		{"typed_nil", typedNil},
		{"wrong_type", &climsg.SCLogin{Code: climsg.SCLogin_Succeeded}},
		{"err_server_code", &climsg.SCHeartbeat{Code: climsg.SCHeartbeat_ErrServer}},
		{"err_time_code", &climsg.SCHeartbeat{Code: climsg.SCHeartbeat_ErrTime, ServerTime: 100}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Error(t, assertHeartBeatExec(nil, &climsg.CSHeartbeat{}, tc.sc))
		})
	}

	require.NoError(t, assertHeartBeatExec(nil, &climsg.CSHeartbeat{}, &climsg.SCHeartbeat{
		Code:       climsg.SCHeartbeat_Succeeded,
		ServerTime: 100,
	}))
}

func TestHeartbeatTaskReceivePropagation(t *testing.T) {
	t.Parallel()
	task := NewHeartbeatTask()

	okData, err := proto.Marshal(&climsg.SCHeartbeat{Code: climsg.SCHeartbeat_Succeeded, ServerTime: 100})
	require.NoError(t, err)
	require.NoError(t, task.Receive(nil, &clipkt.Packet{
		Mod:  int32(climod.ModuleID_System),
		Seq:  int32(cliseq.SystemSeq_Heartbeat),
		Data: okData,
	}))

	errData, err := proto.Marshal(&climsg.SCHeartbeat{Code: climsg.SCHeartbeat_ErrTime, ServerTime: 100})
	require.NoError(t, err)
	require.Error(t, task.Receive(nil, &clipkt.Packet{
		Mod:  int32(climod.ModuleID_System),
		Seq:  int32(cliseq.SystemSeq_Heartbeat),
		Data: errData,
	}))
}
