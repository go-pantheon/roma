package biz

import (
	"github.com/google/wire"
)

var ProviderSet = wire.NewSet(NewDeliveryStore, ProvideTimerStore, ProvideUserUseCaseWithTimers)
