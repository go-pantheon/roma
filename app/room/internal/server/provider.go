package server

import (
	"github.com/go-pantheon/roma/app/room/internal/placement"
	"github.com/go-pantheon/roma/app/room/internal/server/registry"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/google/wire"
)

var ProviderSet = wire.NewSet(
	registry.ProviderSet,
	NewGRPCServer,
	NewHTTPServer,
	admission.New, admission.NewRegistrar, NewDependencies,
	NewEtcd, NewNode, placement.Preference,
)
