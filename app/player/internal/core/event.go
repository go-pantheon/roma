package core

import (
	"github.com/go-pantheon/roma/pkg/universe/life"
)

const (
	EventStorageItemUpdated           = life.WorkerEventType(iota + 1) // storage updated. args: item IDs, item balances
	EventStoragePackUpdated                                            // storage updated. args: pack IDs
	WorkerEventTypeHeroUpdated                                         // hero updated. args: none
	WorkerEventTypeEffectParamUpdated                                  // effect param updated. args: none
)

type argKeyStorageItemIDs struct{}
type argKeyStorageItemBalances struct{}
type argKeyStoragePackIDs struct{}
type argKeyHeroIDs struct{}
type argKeyEffectParamIDs struct{}

var (
	ArgKeyStorageItemIDs      = argKeyStorageItemIDs{}
	ArgKeyStorageItemBalances = argKeyStorageItemBalances{}
	ArgKeyStoragePackIDs      = argKeyStoragePackIDs{}
	ArgKeyHeroIDs             = argKeyHeroIDs{}
	ArgKeyEffectParamIDs      = argKeyEffectParamIDs{}
)
