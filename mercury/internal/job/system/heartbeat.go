package system

import (
	"fmt"
	"time"

	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/mercury/gen/task/system"
	"github.com/go-pantheon/roma/mercury/internal/core"
	"google.golang.org/protobuf/proto"
)

func NewHeartbeatTask() *system.HeartbeatTask {
	return system.NewHeartbeatTask(&climsg.CSHeartbeat{
		ClientTime: time.Now().Unix(),
	}, assertHeartBeatExec)
}

func assertHeartBeatExec(_ core.Worker, _, sc proto.Message) error {
	resp, ok := sc.(*climsg.SCHeartbeat)
	if !ok || resp == nil {
		return fmt.Errorf("invalid heartbeat response: %T", sc)
	}
	if resp.Code != climsg.SCHeartbeat_Succeeded {
		return fmt.Errorf("heartbeat failed: code=%s", resp.Code)
	}
	return nil
}
