package constants

import "time"

const (
	WorkerPushTimeout         = time.Second * 3
	WorkerPersistTimeout      = time.Second * 5
	WorkerSecondTickDuration  = time.Second
	WorkerMinuteTickDuration  = time.Minute
	WorkerPersistTickDuration = time.Second * 10
	WorkerReconnectGrace      = time.Second * 15
	WorkerEventSize           = 512
	WorkerReplySize           = 1024
	ManagerStopTimeout        = 30 * time.Second
)
