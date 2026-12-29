# roma 结构

`app/player/`、`app/room/` 和 `app/broadcaster/` 分别处理玩家、房间和广播。跨服务行为需要核对调用方、状态变化与消息顺序。

协议来源在 `api/`，生成代码在 `gen/`。本地工作区通过 `go.work` 引用 `deps/` 下的三个 Fabrica 模块。请在各自的源仓库维护共享代码。

房间写入和分片交接见[大厅与房间](spaces.md)。支付和 PvP 成交边界见[结算](settlement.md)。

## Player 管理请求

在受信网络内，gRPC 管理请求沿用内部服务或管理员身份。HTTP 还要求开发环境。调用方身份需要由可信上游保证，不能把状态字段当成对外认证机制。

用户快照、物品配置和订单管理按各自请求中的业务条件处理，无需指定玩家 OID，也不会加载玩家。旧订单状态变更沿用原来的条件更新，带权益的订单由[结算域](settlement.md)处理。库存管理 AddItem 暂不开放，内部调用返回 Unimplemented。玩家自己的背包请求仍按原写权规则执行。

## 公开消息

普通单推在发布前直接读取当前目录，不复用缓存提示。没有路由时不发布。单推、全服广播和多播均经专用 Redis 发布管线。普通发布收到明确拒绝时返回错误，发布回执丢失时返回带 `publish outcome unknown` 的错误，客户端不得据此补发。目录可能滞后，确认只表示 Redis 回复，不保证在线送达。

### 公开多播

调用方通过 `pkg/client/broadcaster.Publisher` 按请求的 Color 发现 `roma.broadcaster.service`。广播服务在 `janus.gate.interface` 名下查询完整名单的路由，同一端点只发一条 Redis PUBLISH。私密消息和玩家状态沿用[绑定流](spaces.md#绑定内的推送)。

需要判断结果时，调用 `MulticastWithReport` 一次并同时检查返回的报告和错误。旧的 `Multicast` 只返回错误。gRPC 通过尾部元数据 `roma-multicast-v1` 依次返回四个逗号分隔的非负整数。HTTP 和旧服务没有这份报告。客户端遇到缺失、损坏或不一致的报告会返回 `multicast.ErrUnavailable` 并保留原始错误。

| 字段 | 单位 | 含义 |
| --- | --- | --- |
| Missing | 人 | 名单中缺少路由的人数。全部缺失时不发布并返回错误 |
| Confirmed | 端点 | 收到 Redis 发布确认，订阅数可为零 |
| Rejected | 端点 | Redis 明确拒绝 |
| Unknown | 端点 | 未取得可判定的回复，消息可能已发布 |

部分缺少路由且已发布的端点都确认时调用仍成功。有拒绝或结果未知时调用失败，报告仍可用。不要因调用失败或报告丢失重发整批。即使全部确认也无法判断玩家是否收到消息。
