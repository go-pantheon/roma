package server

import (
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/google/wire"
)

var ProviderSet = wire.NewSet(
	NewGRPCServerWithScope,
	NewHTTPServerWithScope,
	NewCallers,
	NewEtcdClient,
	NewNode,
	NewDependencies,
	admission.New,
	admission.NewRegistrar,
)
