package client

import (
	"github.com/go-pantheon/roma/pkg/client/broadcaster"
	"github.com/go-pantheon/roma/pkg/client/room"
	"github.com/google/wire"
)

var ProviderSet = wire.NewSet(
	NewDiscovery,
	broadcaster.ProviderSet,
	room.ProviderSet,
)
