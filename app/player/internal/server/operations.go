package server

import (
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	gamedatav1 "github.com/go-pantheon/roma/gen/api/server/player/admin/gamedata/v1"
	rechargev1 "github.com/go-pantheon/roma/gen/api/server/player/admin/recharge/v1"
	storagev1 "github.com/go-pantheon/roma/gen/api/server/player/admin/storage/v1"
	useradminv1 "github.com/go-pantheon/roma/gen/api/server/player/admin/user/v1"
	"github.com/go-pantheon/roma/pkg/serverlog"
)

var playerGRPCOperations = serverlog.AllowOperations(
	useradminv1.UserAdmin_UserList_FullMethodName,
	useradminv1.UserAdmin_GetById_FullMethodName,
	storagev1.StorageAdmin_AddItem_FullMethodName,
	gamedatav1.GamedataAdmin_GetItemList_FullMethodName,
	rechargev1.RechargeAdmin_GetOrderList_FullMethodName,
	rechargev1.RechargeAdmin_GetOrderById_FullMethodName,
	rechargev1.RechargeAdmin_UpdateOrderAckStateById_FullMethodName,
)

var playerHTTPOperations = serverlog.AllowOperations(
	useradminv1.OperationUserAdminUserList,
	useradminv1.OperationUserAdminGetById,
	storagev1.OperationStorageAdminAddItem,
	gamedatav1.OperationGamedataAdminGetItemList,
	rechargev1.OperationRechargeAdminGetOrderList,
	rechargev1.OperationRechargeAdminGetOrderById,
	rechargev1.OperationRechargeAdminUpdateOrderAckStateById,
	climsg.OperationUserServiceLogin,
	climsg.OperationUserServiceUpdateName,
	climsg.OperationUserServiceSetGender,
	climsg.OperationDevServiceDevList,
	climsg.OperationDevServiceDevExecute,
	climsg.OperationSystemServiceHeartbeat,
	climsg.OperationStorageServiceUsePack,
	climsg.OperationHeroServiceHeroLevelUpgrade,
)
