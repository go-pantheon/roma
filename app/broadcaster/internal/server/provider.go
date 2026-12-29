package server

import (
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/google/wire"
)

var ProviderSet = wire.NewSet(
	NewGRPCServer,
	NewHTTPServer,
	NewCallers,
	NewEtcdClient,
	NewNode,
	NewDependencies,
	admission.New,
	admission.NewRegistrar,
)
