# roma 结构

`app/player/`、`app/room/` 和 `app/broadcaster/` 分别处理玩家、房间和广播。
历史迭代记录与回退基线见 [CHANGELOG.md](../CHANGELOG.md)，跨服务决策见 [docs/adr/](adr/)。
房间写入与分片交接见 [大厅与房间](spaces.md)，支付与 PvP 成交边界见 [结算](settlement.md)。

## 1. 服务职责与边界

| 服务 | 职责 | 关键约束 |
| --- | --- | --- |
| `app/player` | 玩家状态、背包/英雄、支付自动兑现 | 单键 `life.Worker` 串行执行；Mongo 按 `_id` + 代际 CAS 写入 |
| `app/room` | 大厅房间与同宿公会域（`mod=8` v1/v2） | 固定分片 + 共享 `pkg/activation` 单键串行；Redis 目录（含公会投影按 `_id` 核实）+ Mongo 按 `_id` 读写；[ADR-0084](adr/0084-room-janus-entity-downlink.md) |
| `app/broadcaster` | 单推、多播、全服公开公告发布 | 受信内网直连 IPv4 名单；gRPC 尾部返回逐目标回执 |
| `mercury` | 模拟客户端与公开门面 `mercury/client` | 发后失同步锁存 `client.ErrDesynced`；重连须先只读查证 |

协议来源在 `api/`，生成代码在 `gen/`；`deps/` 下三个 Fabrica 子模块经 `go.work` 映射。
`python3 -B roma/tools/packet.py --check` 同时校验子模块 `.proto` 树与生成代码零漂移。

## 2. Player 管理与玩家生命周期

- **HTTP 边界**：仅在开发环境挂载 7 条管理路由，普通玩家动作一律经 Janus 与 Player 隧道处理。
- **库存 `AddItem`**：管理端暂不开放，内部调用返回 `Unimplemented`。
- **建档与初始化**：启动校验英雄/等级表/资源表重复 ID 与可达性；失败同步清空双层全局配置。
- **看门狗与检查点**：`Manager.watch` 经 `ownership.ProgressAt` 追踪最老卡死 worker/冷加载；`life.Context` 提供 `WorkerDone()`、`Checkpoint()`（失败锁存禁重试与 `Release`）、`HasSession()` 与 `OwnerEpoch()`。
- **持久化定时任务**：`pkg/timers` 使用 PG `player_timers`（`(scope, sid, uid, kind, task_key)` 软状态取消与幂等、运行态无 `DELETE`、`owner_epoch` 围栏）；在线走按需 `next-due` `time.Timer`（`PlayerDriver`），离线经 `FOR UPDATE SKIP LOCKED`（`Runner`）调 `Manager.Execute` 单键串行唤醒并支持换主恰一次恢复。
- **秒级 tick**：尾回调独立执行，常规错误经 `errors.Join` 聚合；仅 `ownership.ErrFenced` 短路尾回调。
- **退出排空**：`Manager.Stop(ctx)` 配合 `DrainReport()` 汇总 `First`/`Unknown`/`Pending`/`Complete`。
- **失败日志**：gate/worker/room 失败路径在源头输出固定摘要与有限错误类别，不带身份与堆栈。

## 3. 结算自动兑现与只读诊断

- 开关 `PANTHEON_PAYMENT_DELIVERY` 默认关闭（仅接受未设置/`0`/`1`），仅覆盖新成交订单，不回填旧单。
- 在线兑现经 `DeliveryInFlight` 单飞移出 actor 读写 PG，结果经 `EmitEventFunc` 回投并静默入包、同快照 CAS 写入单槽不可变 `DeliveryReceipt`。
- 离线批次 `DeliverOfflineBatch` 在单次激活内逐单 `Checkpoint()` 提交，真人上线附着时提前让出。
- `settle purchase` 在开启发货开关时于同事务向 `player_timers` 写入 `payment_delivery_wakeup` 唤醒任务，由 `biz/timers.go` 经 `timers.Runner` 触发离线排空，严禁回填历史旧单。
- 下一轮或新主核对 PG 后幂等 `Ack`；满仓或异常奖品整单挂起，输出有界原因指标 `pantheon_player_delivery_blocked_total{reason}` 与 60s 限频脱敏 `WARN`。
- `settle delivery-status` 通过单一 `REPEATABLE READ READ ONLY` 事务诊断阻塞与证明，不修库。
- `settle delivery-recover` 对 `payment_deliveries` 提供带 `state_version` 条件的 `block`/`quarantine`/`release` 软状态管理（`release` 须经目录只读核验通过），严禁伪造 `Ack` 或回填历史旧单。
- `settle purchase` 坏表输出固定 `stage=catalog_load`，不泄露路径与 DSN。
- 详情见 [ADR-0051](adr/0051-payment-auto-delivery.md) 与 [settlement.md](settlement.md)。

## 4. 公开消息与广播

- `Push` 与 `Multicast` 经专用 Redis 发布管线；`MulticastWithReport` 返回 `roma-multicast-v1` 四项统计。
- 全服 `Broadcast` 支持三模式：默认 Redis（已弃用，可用 `PANTHEON_BROADCAST_DISABLE_REDIS=1` 禁用）、`PANTHEON_BROADCAST_GATES` 静态直连、`PANTHEON_BROADCAST_DISCOVERY=1` 动态发现；最大网关数由 `PANTHEON_BROADCAST_MAX_GATES` 配置（默认 `16`、硬上限 `256`），发现模式先按 `(profile, color)` 隔离异环境记录并按 `pantheon.boot` 复用长连接。
- 直连与动态模式互斥，仅放行冻结公开公告（`mod=7, seq=1`），无重试不回落 Redis，HTTP `POST /broadcast` 返 501。
- 正式 Player 不再依赖 Broadcaster 客户端。详情见 [ADR-0052](adr/0052-direct-gateway-broadcast.md)。

## 5. 启动、注册与多服隔离

- Player、Room、Settle、Broadcaster 共用 `pkg/startup` 一次性同步快照，禁用异步 `Watch`。
- `pkg/startup/topology.go` 与 `cmd/topologycheck` 承担 `pantheon.topology/v1` 及 `deploy/config_bundle.py` 输出的 Go 侧权威校验（跨侧开关、作用域、端口唯一性、广播互斥与脱敏）。
- 第三方 Redis/etcd 日志被安全适配器与 `zap.NewNop()` 隔离，注册成功后才开启运行期日志。
- `PANTHEON_ETCD_CLUSTER_ID` 控制同集群多地址 etcd 注册与防漂移（见 [ADR-0050](adr/0050-multi-etcd-registration.md)）。
- `PANTHEON_SID` 控制本服逻辑服号与隧道元数据校验（见 [ADR-0073](adr/0073-pantheon-sid-isolation.md)）。
- Room 正式入口不加载 `gamedata`，保留 `-gamedata` 参数兼容。

## 6. 核心环境变量

| 变量 | 服务 | 默认 / 规则 |
| --- | --- | --- |
| `PANTHEON_SID` | Player / Room | 未设默认 `1`；显式须为规范正 `int64` |
| `PANTHEON_MULTI_SID` | Player / Room / Broadcaster | 未设单服；仅接受 `"1"` |
| `PANTHEON_ETCD_CLUSTER_ID` | Player / Room / Broadcaster | 未设仅单地址；设置后 1–16 去重规范地址 |
| `PANTHEON_PAYMENT_DELIVERY` | Player / Settle | 未设/`0` 关闭；`"1"` 开启新单自动兑现 |
| `PANTHEON_TIMERS` | Player / Settle | 未设/`0` 关闭；`"1"` 启用 PG `player_timers` 持久化定时器 |
| `PANTHEON_GUILD` | Room | 未设/`0` 关闭；`"1"` 启用同宿公会域 |
| `PANTHEON_GUILD_WRITE_V1` | Room | 未设/`0` 写 v2；`"1"` 阶段 1 滚动兼容（写 v1 禁写 v2） |
| `PANTHEON_BROADCAST_CALLERS` | Broadcaster | 直连调用方 IPv4 白名单 |
| `PANTHEON_BROADCAST_GATES` | Broadcaster | 1–`MaxGates` 静态 `IPv4:port`（与发现模式互斥） |
| `PANTHEON_BROADCAST_MAX_GATES` | Broadcaster | 默认 `16`，硬上限 `256`（仅规范十进制整数） |
| `PANTHEON_BROADCAST_DISABLE_REDIS` | Broadcaster | 未设/`0` 允许遗留；`"1"` 禁用 Redis 公开广播 |
| `PANTHEON_BROADCAST_DISCOVERY` | Broadcaster | 未设关闭；`"1"` 启用动态网关快照直推 |
