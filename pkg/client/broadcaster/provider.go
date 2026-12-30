package broadcaster

import (
	"github.com/google/wire"
)

var ProviderSet = wire.NewSet(NewConnFromEnv, NewGateRouteTableFromEnv, NewPublisher)
