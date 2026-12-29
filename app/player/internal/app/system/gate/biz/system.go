package biz

import (
	"log/slog"
	"math"

	"github.com/go-pantheon/roma/app/player/internal/core"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
)

const MaxOffsetSec = 30

type SystemUseCase struct {
	log *slog.Logger
}

func NewSystemUseCase(mgr *core.Manager, logger *slog.Logger) *SystemUseCase {
	uc := &SystemUseCase{
		log: logger.With("module", "player/system/gate/biz"),
	}

	return uc
}

func (uc *SystemUseCase) Heartbeat(ctx core.Context, cs *climsg.CSHeartbeat) (*climsg.SCHeartbeat, error) {
	sc := &climsg.SCHeartbeat{}

	u := ctx.User()
	t := ctx.Now().Unix()

	if u.System().FirstHeartBeatCompleted() && heartbeatOffsetExceeded(cs.ClientTime, t) {
		sc.Code = climsg.SCHeartbeat_ErrTime
		sc.ServerTime = t

		return sc, nil
	}

	u.System().SetFirstHeartBeatCompleted()

	sc.ServerTime = t
	sc.Code = climsg.SCHeartbeat_Succeeded

	return sc, nil
}

func heartbeatOffsetExceeded(clientTime, serverTime int64) bool {
	if serverTime >= math.MinInt64+MaxOffsetSec && clientTime < serverTime-MaxOffsetSec {
		return true
	}
	if serverTime <= math.MaxInt64-MaxOffsetSec && clientTime > serverTime+MaxOffsetSec {
		return true
	}
	return false
}
