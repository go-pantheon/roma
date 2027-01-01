# roma CHANGELOG

本文件归档历史迭代变更记录、演示入口子命令与回退基线。
现行系统结构与契约见 [docs/architecture.md](docs/architecture.md)，关键跨服务决策见 [docs/adr/](docs/adr/)。

## R89.1–R89.3（2027-01-01）

- 正式服务启动接线：`app/player` Wire 接入 `ProvideTimerStore` / `ProvideUserUseCaseWithTimers`（受 `cleanup` 优雅停止）并收敛 `NewDeliveryStore` 至 `startup.LoadRuntimeConfigFromEnv()`；`app/room` Wire 接入 `guild.NewProductionWithDirectory`（注入 `RedisDirectory` 与 `SweepActiveExpiredApplicants` 周期扫描）并收敛 `guild.Enabled()` 至 `LoadRuntimeConfigFromEnv()`。
- Room→Janus 双向公会下行：`app/room/internal/intra/service` 实现线程安全 `guildStreams` hub 与有界 `pushCh` 泵协程（在发送泵内单调分配 `Index`），注入 `guild.Runtime.SetDownlinkPublisher`，配合 Janus `base/link.go` 围栏校验接收 `GuildV2SeqPostMessage` 主动下推帧。
- 依赖与骨架收口：同步 `deps/fabrica-util` 至 `ec74a16`（含 `compress.DecompressLimit` 与 64 KiB 池上限）；公会新增 `PANTHEON_GUILD_WRITE_V1` 阶段 1 滚动写入兼容开关；`pkg/space/runtime.go` 全面迁入共享泛型 `pkg/activation.Host`。
- 独立复审修复（R89.5）：`writeV1` 保存补齐 `leader`/`closed` 并拒绝覆写既有 v2 文档；任意 v2 写变更前统一执行 `upgradeToV2()`；`guild.Runtime.Search` 经 actor 消除锁外读竞争并由 `openProductionWithHealth` 注入 `_id` 权威读回调；`PlayerDriver` 在 `Login` 挂接（重挂非阻塞取消旧协程）；`serveGuildSearch` 补齐 `ownership.Window.Accept`；`topologycheck` 按 `PANTHEON_BROADCAST_MAX_GATES` 校验静态网关上限。

## R88（2026-12-31）

- 多区服多实例与 Broadcaster 扩容复用：
  - `pkg/downlink` 新增 `PANTHEON_BROADCAST_MAX_GATES`（默认 `16`、硬上限 `256`）与 `PANTHEON_BROADCAST_DISABLE_REDIS`（显式关闭已弃用的 Redis 公开广播）；提供 `ResolveMaxGates`/`ParseGatesWithLimit`/`ParseReportWithLimit`。
  - `app/broadcaster/internal/data/discovery.go` 改为**先按 `(profile, color)` 过滤再严格解析**（避免异环境坏注册拖垮本环境广播，同环境坏行仍 fail-closed），并按 `pantheon.boot` 复用 gRPC 长连接、自动驱逐已下线 boot；`domain/pub.go` 对遗留 Redis 公开广播输出单次弃用告警。
  - `pkg/localstack` 增补双 `SID`（1/2）× 四网关隔离与单网关故障隔离测试。

## R87（2026-12-31）

- 本地回环集成编排：新增 `pkg/localstack`（基于 R86 `startup.DefaultTopology`/`ValidateTopology` 拉起 `127.0.0.1:0` 回环 gRPC 网关监听、`timers.Runner`+`life.Manager` 与 HTTP `/readyz` 探针，覆盖定时唤醒、双网关直推、单端 `partial` 与跨域 `rejected` 隔离及干净停机）。配合 `verification/localstack/run.py` 实现与 OrbStack k8s（`deploy/local.py`）职责分离的单命令本机回环验收。

## R86（2026-12-31）

- 统一拓扑配置与 Go 侧契约校验：在 `pkg/startup/topology.go` 新增 `pantheon.topology/v1`（`DefaultTopology`/`ValidateTopology`/`ValidateRedacted`/`ValidateConfigBundleJSON`），覆盖单/多 `SID`、多传输、公会 v1/v2 跨侧一致、支付与 `player_timers` 配对、禁历史回填、广播互斥与密钥脱敏检查；新增独立命令行 `cmd/topologycheck`（`generate`/`validate`/`validate-bundle`）供 `deploy` 委托校验。

## R85（2026-12-31）

- 公会解散墓碑、冷恢复与代际隔离：实现 `applyDissolve`（`seq=213`，仅会长可执行），原子写入 `closed: true` 墓碑、清理目录投影并立即退役槽位；解散 ID 不可复用，同玩家其他公会不受影响；空闲卸载后冷恢复保持完整 v2 状态，旧代迟到写被 `Epoch`/墓碑围栏拒绝。

## R84（2026-12-31）

- Room→Janus 带写权实体下行设计：新增 [ADR-0084](docs/adr/0084-room-janus-entity-downlink.md) 与 `guild/downlink.go`（`DownlinkEvent`/`DownlinkPublisher`/单调 `(Epoch, Version)` 水位 `DownlinkFence`），与无写权 Redis 公开广播完全隔离。
- 有界公会消息与离线申请过期：实现 `SeqV2PostMessage`（`211`，上限 512 B、滚动保留最近 100 条、仅成员可读写）与 `SeqV2ListMessages`（`212`，走 `rd1` 读背压）；新增 `pruneExpiredApplicants` 惰性过期及 `SweepExpiredApplicants` 定时清理，冷卸载重载后过期申请不可审批并自动释放名额。

## R83（2026-12-31）

- 公会目录搜索与投影：新增 `app/room/internal/guild/directory.go`（`MemoryDirectory` 与 Redis Hash `RedisDirectory`，零 Mongo 非 `_id` 扫描），在 `Runtime.commit` 后同步摘要，检索时按 `_id` 回查权威状态并自动剔除已关闭/不存在项；`TunnelService` 支持 `SeqV2Search`（`obj=1`）无写权查询流。

## R82（2026-12-31）

- 公会角色权限与原子转让：实现 `applySetRole`（`seq=208`，仅会长可任免管理）与 `applyTransferLeader`（`seq=209`，单次 CAS 快照原子更新显式 `leader` 与 `role`，不依赖数组下标 `members[0]`）；补全管理/成员/申请者/访客权限矩阵与失败保真单测。

## R81（2026-12-31）

- 公会 v2 成员生命周期：在 `app/room/internal/guild` 实现 `applyReject`（`seq=205`）、`applyLeave`（`seq=206`）与 `applyKick`（`seq=207`），严格区分会长/管理/普通成员权限边界，禁止会长直接退会或自踢，保留同玩家跨 `SID`/同色允许多公会及冷重载一致。

## R80.5（2026-12-31）

- 共享激活骨架 `pkg/activation`：抽取单键 `actor.Group`、冷加载限流、槽位容量预约、未知结果钉死、空闲释放与 `ReadGate`（`rd1`）读背压；`app/room/internal/guild/runtime.go` 委托给 `activation.Host[State]`，`pkg/space/runtime.go` 复用 `activation.ReadGate`。
- 公会 v2 协议与模型：推进 `api/client` 至 `9fe4081` 并同步 `gen/api/client`（`packet.py` 纳入 `message/guild_service.proto`）；`state.go` 支持 `schema_version=2`、显式 `leader`/`role`/`max_members`/`joined_at`/`applied_at`/`expire_at` 与 v1 惰性双读（v1 `encodeOK` 遇 >2 成员安全拒绝防溢出）；`protocol_v2.go` 实现 `201..204` Protobuf 编解码。
- Mongo 校验放宽：`guild/mongo.go` 的 `verifySpecs`/`validGuildIndexes` 放宽为校验 `guilds` 必需集合 UUID 与唯一合法 `_id_` 索引，允许扩展集合与二级索引，并更新相关单测与健康漂移用例。

## R80（2026-12-31）

- 异常订单软状态与受控管理恢复：`payment_deliveries` 新增 `state_version`、`block_reason`、`blocked_since` 及互斥 CHECK，支持 `state IN ('pending','delivered','blocked','quarantined')`；`delivery-status` 只读诊断透出脱敏状态版本与阻塞原因。
- 新增 `settlement.RecoverDelivery` 与 `settle delivery-recover` 子命令：支持 `block`/`quarantine`/`release` 带 `expected_version` 条件转换；`release` 强制要求非空目录只读校验确认 `FrozenOK && PrizeStatus == ok`，支持同事务写入 `player_timers` 唤醒任务；严禁篡改 `delivered`、伪造 `Ack` 或回填历史旧单。

## R79（2026-12-31）

- 新单离线自动兑现：`pkg/settlement/schema.sql` 同步纳入 `player_timers` 建表与部分索引；`settle purchase` 在开启 `PANTHEON_PAYMENT_DELIVERY=1` 时于同一 PostgreSQL 事务内写入 `payment_deliveries` 与 `player_timers` 唤醒任务（`kind=payment_delivery_wakeup`），关闭开关或重跑 `Init` 不插入且不回填历史旧单。
- Player 离线唤醒处理：`biz/timers.go` 注册 `KindPaymentDeliveryWakeup` 处理器调用 `DeliverOfflineBatch(ctx, 8)`（单次激活内逐单 `Checkpoint()` 提交，真人上线附着时提前让出不卸载，满批自动重调度，毒单/空队直接完结）。

## R78（2026-12-31）

- 定时任务取消、幂等与代际围栏验证：新增 `pkg/timers/fencing_recovery_test.go` 与真实 PostgreSQL 19 回归用例，覆盖未到点/在途软状态取消（不删行）、已完成任务拒绝取消、同键幂等与异载荷冲突、`owner_epoch` 围栏拒绝旧主迟到回调/`Complete`/`Reschedule`/`Cancel`，以及 `Checkpoint()` 后崩溃换主的恰一次恢复。

## R77（2026-12-31）

- 持久化定时任务包 `pkg/timers`：在 Player 既有 PostgreSQL 建软状态表 `player_timers`（主键 `(scope, sid, uid, kind, task_key)`、部分索引 `player_timers_due`/`player_timers_player`、运行态仅授 `SELECT/INSERT/UPDATE`），同时提供同语义 `MemoryStore` 与 `ScheduleTx`。
- 在线与离线调度：`life.Context` 新增 `OwnerEpoch()`；`PlayerDriver` 为在线玩家维护单一按需 `next-due` `time.Timer`（无自定义 `Clock` 接口，绑定 `WorkerDone()`）；`Runner` 通过 `FOR UPDATE SKIP LOCKED` 批量认领并经 `Manager.Execute` 单键串行唤醒实体。
- 架构接入：`app/player/internal/schema` 将 `player_timers` 纳入 `Init`/`checkPlayer`；`app/player/internal/app/user/gate/biz/timers.go` 提供可选 `SetTimerStore`/`ScheduleTimer`/`StartTimerScheduler` 钩子。

## R76.8（2026-12-31）

- 在线支付兑现异步化（A1）：`deliverTick` 在有 `mgr` 时将 `HasPending`/`Get`/`Ack`/`NextPending` 移出 Player actor，经 `DeliveryInFlight` 单飞、`WorkerDone()` 取消与三次写权核验后通过 `EmitEventFunc` 回投。
- 毒单与容量阻塞可观测（A2）：`applyDeliveryPrize` 返回有界 `deliveryBlockReason` 枚举，新增低基数 `pantheon_player_delivery_blocked_total{reason}` 计数与 60s 限频脱敏 `WARN` 日志。
- 秒级 tick 尾回调隔离（A3）：`secondTick` 改为 `errors.Join` 聚合常规与尾回调错误，仅在 `ownership.ErrFenced` 时短路尾回调。
- 按 worker 看门狗（A5）：`pkg/ownership` 新增 `ProgressAt(node, at)`，`life.Manager.watch` 扫描在途加载与各 worker 最老时间戳，防止单一卡死 worker 被健康 tick 掩盖。
- 离线批次检查点（A6）：`life.Context` 新增 `WorkerDone()`、`Checkpoint()`（失败锁存 `checkpointErr` 禁止 `drain` 重试保存与 `Release`）与 `HasSession()`，新增 `DeliverOfflineBatch`。
- 集中式运行配置：`pkg/startup/runtime_config.go` 汇总 `PANTHEON_SID`、`PANTHEON_MULTI_SID`、`PANTHEON_PAYMENT_DELIVERY` 与 `PANTHEON_GUILD` 校验。

## R76.5（2026-12-31）

- 依赖与协议：收敛 `deps/fabrica-net`、对齐 `api/{client,server,db}` 子模块；`tools/packet.py --check` 新增离线全量 `.proto` 树一致性校验 `check_submodules`。
- 文档拆分：将现行契约保留在 `docs/architecture.md`，历史演进与回退基线归档至 `CHANGELOG.md` 与 `docs/adr/`。

## 历史架构变更归档（R30–R76）

# roma 结构

`app/player/`、`app/room/` 和 `app/broadcaster/` 分别处理玩家、房间和广播。跨服务行为需要核对调用方、状态变化与消息顺序。

协议来源在 `api/`，生成代码在 `gen/`。本地工作区通过 `go.work` 引用 `deps/` 下的三个 Fabrica 模块。请在各自的源仓库维护共享代码。

房间写入和分片交接见[大厅与房间](spaces.md)。支付和 PvP 成交边界见[结算](settlement.md)。

## Player 管理请求

在受信网络内，gRPC 管理请求沿用内部服务或管理员身份。HTTP 还要求开发环境，并且只挂载 7 条管理路由（用户查询与列表、物品配置列表、库存 `AddItem`、订单查询、列表与状态更新 `PATCH`）。原 5 组 8 条普通玩家开发 HTTP 动作路由（User、Dev、System、Storage、Hero）已移除，就绪后返回 404，未知 HTTP 请求由过滤层直接拒绝且不再加载玩家。普通玩家动作统一经 Janus 与 Player 隧道处理。调用方身份需要由可信上游保证，不能把状态字段当成对外认证机制。

用户快照、物品配置和订单管理按各自请求中的业务条件处理，无需指定玩家 OID，也不会加载玩家。旧订单状态变更沿用原来的条件更新，带权益的订单由[结算域](settlement.md)处理。库存管理 AddItem 暂不开放，内部调用返回 Unimplemented。玩家自己的背包请求仍按原 gRPC 与隧道写权规则执行。依赖旧开发 HTTP 玩家动作入口的本地工具应改走 Janus 与 Player 隧道；如确实需要恢复这些旧路由，须回退相应的 Roma 服务端版本（如 `af156af`）而非演示包，独立演示包不监听这些旧路由。

## 新玩家建档

启动时检查每名英雄引用的等级表和起始等级，从起始等级起不得断级。拒绝重复的英雄、等级表或等级。升级前校验等级和费用，配置损坏时不扣料。加载配置时检查 `HeroConstant` 声明的英雄是否存在、有无重复。英雄解锁和初始道具添加都要成功，管理器才会保存第一份正式快照。普通创建错误会中止登录并释放写权。版本 0 的预留记录允许修复后重新建档，已保存的玩家不会重新获得初始奖励。写权失效和保存结果未知仍按原有恢复规则处理。

## 开发玩家初始化

开发环境的 Generate Admin Player 在玩家事件队列中补齐缺少的角色和道具，不重建已有角色。角色与库存、BSON 根字段 `dev_admin_initialized: true` 由同一次带写权和版本条件的快照保存。旧档缺省为未执行，首次补足差额，无法追溯旧版发放。标记为真时重试直接成功，不恢复库存、不推送、不增加版本。非布尔值以及新建中的真值拒绝加载。

命令请求立即保存。退出通知失败时提示重新登录核对，业务返回表示本次在内存中的处理结果，持久结果以保存确认或重读为准。旧服务按字段更新会保留新标记，但不会执行防重逻辑。回退时停用旧初始化命令。

## 玩家库存

启动加载配置时逐表检查 `ResourceItem`、`ResourcePack` 和 `ResourceRadio` 列表，拒绝同一表内重复的 ID，报错包含表名和重复 ID；随后遍历全部礼包复用 `validateDraw` 检查分组与权重长度、引用抽奖表结构及单次开包抽取上限（互斥分组不累加），未被引用的抽奖表不额外阻断启动，报错包含礼包 ID 及对应抽奖表原因。

在 `validateDraw` 之后，启动加载继续对全部礼包做静态结果检查（不进入运行期开包热路径，不做随机采样或组合穷举）。静态可达性判断忽略零权重路径，同时保留原有结构校验：固定道具超过单品上限直接拒绝；无分组礼包按单一固定分支检查，有分组礼包逐个检查正权重包组，对同道具防溢出累加固定量、组固定量与各引用抽奖表所有正权重分组共同保证的最小量乘以抽取次数，并单独判断是否存在可能产奖的路径（单品下界为零仍可能随机有奖）。R46 在此基础上对每条可达包分支（无组或基础加正权重包组）进一步检查无固定道具且总抽数恰为 1 的单抽场景：对应抽奖表的正权重分组中至少须存在一个非空且每项均不超过单品上限的结果（零权重分组不计入有效结果，单次加载内缓存同抽奖表判定）。只有全部可达包组都确定空奖、确定超单品上限或单抽无任何有效结果时才拒绝，报错包含 `ResourcePack ID` 和原因（含空奖、超上限或无有效单抽原因）。加载任意阶段失败都会同步重置 `gamedata` 业务层与 `gen/gamedata/base` 全部已载入全局配置并保留原错误中止启动（列表与映射可安全查空，单例及原表指针置空；不支持热更新，也不追溯调用方已持有的旧指针），修复配置后重新加载或重启恢复。跨表允许相同 ID，复杂随机组合、合法上限配置、固定包、20 次独立抽取合并及运行期容量守卫保持不变。服务端启动校验回退须切换对应 Roma 服务端版本（如 R46 校验回退至 `9097307`），本地演示异常时再另建空目录整体回退至 R45 独立包（`roomdemo-r45-darwin-arm64.tar.gz`），两者不能混用。

离线跨表诊断位于 `app/player/cmd/playerdemo` 的只读入口 `./roomdemo/roma-player --check-progression`（不新增 `run.py` 模式，不启动服务、网络、账号或写入），复用正式 `loadCatalog` 后按各英雄实际 `HeroBase.Level` 与 `LevelData` 遍历高于起始等级的目标等级（共享等级表不去重，前级不可达仍报后级），以 `uint64` 对比 `CostCosts.ItemList()` 需求与有效上限 `Data().Max()`（`0` 为默认上限且以 `MaxInt64` 截顶），仅在需求大于上限时按英雄、等级、道具稳定排序输出 `升级材料上限不足 hero=<hero> from=<from> to=<to> item=<item> need=<need> max=<max>`，末行输出 `PROGRESSION WARNINGS <N>`（无提示为 `0`，不附 `OK`）。无提示与存在提示均退出 0；坏表、混参或输出失败非零退出且不误报正常。该诊断仅从新玩家正常积攒视角提示升级材料上限可达性，不改加载拒载策略、库存或升级规则，不涉及英雄解锁与升级赠礼，继续保留 `Max=11` 可加载契约；移除该离线诊断须回退 Roma 源码至 `d6afe07`，本地演示包异常时另建空目录整体回退至 R46 独立包（`roomdemo-r46-darwin-arm64.tar.gz`），两者不能混用。

启动加载阶段同时复用 `validateResourceTable` 按 `RechargeProduct.ID` 校验 `RechargeProduct` 列表与映射（不改生成文件），无论顺序如何均拒绝同 `ID` 的完全相同记录、异价记录或不同 `ProductID`（商店 SKU），就绪前报错包含 `RechargeProduct duplicate ID=<id>`，并沿用失败同步重置 `gamedata` 与 `gen/gamedata/base` 两层全局及修复后重载恢复。本次唯一键仅限 `ID`，同 `ProductID` 不同 `ID` 仍可加载；不改动原表价格与奖励、验票、老档或 CLI 模式，也不涉及真实资金。服务端如需回退该重复 ID 校验须切换 Roma 源码至 `fcabf8c`，本地演示包异常时另建空目录整体回退至 R47 独立包（`roomdemo-r47-darwin-arm64.tar.gz`），两者不能混用。

开发环境的库存命令要求正整数 ID 和数量。道具和礼包各有余额，扣礼包不会开奖，也不会扣同号道具。普通新增按配置上限入账，首笔和追加都只记录实际增加的数量。旧存档已有超限余额时，加法保留原值。开包前的容量检查和恢复计时仍各自执行。

开包回包始终带请求中的礼包 ID。未持有或未知礼包返回 `ErrPackNotExist`。奖励无法装入剩余容量时返回 `ErrPackLimit`，礼包和物品均保持原值。配置异常仍返回通用错误。成功回包列出扣除解锁材料前的奖励，最终库存和英雄以保存后重新登录的结果为准。

Clear 先记下要通知的余额，再清空道具、礼包和恢复记录。仅有恢复记录时也登记变化，三者全空时不写入。调时只接收十进制分钟，正数累加，0 重置。开发时间查询显示调时后的玩家时间。登录回包和心跳校时都用请求上下文的服务器时间，任务调度和恢复时钟不变。模拟充值只接受正整数分，累计到玩家的模拟金额，不建订单。调时和充值是累加操作，结果未知时先重读，禁止自动重发。

组合奖励允许只有道具或只有礼包。合并返回新组合，保留原输入。显式空组合或任一非法项在自然恢复和发放之前整批拒绝。正常发放沿用库存上限，按实际增加量通知。升级发放配置礼包仍需单独确定业务规则。

## 玩家退出

`Manager.Stop(ctx)` 按原期限等待，返回首个退场错误或调用方的上下文错误。调用方可读取 `Manager.DrainReport()`，不触发新的停机、保存或释放。

- `First` 保留首错。`Unknown` 累计结果未知的激活或退场次数，包括首错之后的未知结果。
- `Pending` 统计已开始加载且尚未结束的玩家生命周期。等待相同加载的请求不重复计算。
- 只有 `Complete` 为真才表示排空结束。超时后后台可能还在处理，计数为零也不能提前判定完成。排空结束后仍有未知结果的，需按原写入标识核对存储，不能自动重放。

## 玩家业务与房间流式失败日志

Roma 内部业务失败路径的日志在源头收敛，覆盖三类路径：Player gate 业务错误（含开包、英雄、成本等业务失败）、Player Worker 事件处理错误与失败退出，以及 Room tunnel 请求失败与同链路相邻失败日志。

- **源头固定摘要**：直接在记录源头使用固定消息（如开包业务失败为 `use pack failed`）与有限诊断字段（包含模块/操作区分与有限错误类别 `kind`，不承诺类别具体枚举值），不依赖事后日志过滤，不传入可能携带业务身份的日志上下文，不输出业务 ID（如 `uid`/`oid`）、请求载荷、原始错误原文或堆栈。
- **保留语义与边界**：保持原有日志级别、操作区分、客户端回复（如开包配置异常继续返回 `ErrUnspecified`）、内部错误链、SLI、脏标、保存与重连行为。本收敛仅限业务失败路径，不变更 dev 显式协议调试日志与正常运行日志，不新增产品模式或演示宿主过滤。
- **验证与回退**：独立演示包可在临时拷贝中仅修改 `ResourcePack.json`（无固定道具且 `Radios` 计数为 2）与 `ResourceRadio.json`（仅含空组与超限组）后直接运行 `roma-player --inventory` 复现运行期开包失败摘要日志与 `ErrUnspecified`（单抽全无效样本已由 R46 在启动阶段拦截；原包运行正常），其余失败路径与反例由源仓 Go 测试覆盖。服务端日志改动回退须切换对应 Roma 服务端版本（如 `0cb8683`）；仅本地演示本身异常时另建空目录整体回退至 R45 独立包（`roomdemo-r45-darwin-arm64.tar.gz`），勿混用各版程序。

## 公开消息

普通单推在发布前直接读取当前目录，不复用缓存提示。没有路由时不发布。单推、全服广播和多播均经专用 Redis 发布管线。普通发布收到明确拒绝时返回错误，发布回执丢失时返回带 `publish outcome unknown` 的错误，客户端不得据此补发。目录可能滞后，确认只表示 Redis 回复，不保证在线送达。

### 受信集群内调用

[HTTP](../app/broadcaster/internal/server/http.go) 和 [gRPC](../app/broadcaster/internal/server/grpc.go) 同时注册 [PushService](../api/server/broadcaster/service/push/v1/push.proto)。两端的异常恢复、元数据、追踪、指标和日志中间件均不承担调用方认证。HTTP 和 gRPC 共用直连地址名单，忽略转发头。部署方负责网络隔离与上游授权。注册、Redis 探测、准入计数和停机排空与主服务共用 admission。排空前已接纳的发布可继续，超时后保留未知结果。HTTP 的三个 POST 入口与 gRPC 共用发布逻辑，HTTP 无多播尾部报告。具体参数见[调用说明](../tools/roomdemo/README.md#调用已部署的-broadcaster)。

广播 HTTP 服务端、gRPC 服务端及 [gRPC 客户端](../pkg/client/broadcaster/conn.go) 共用 [pkg/broadcastlog](../pkg/broadcastlog/middleware.go) 记录请求与 panic 恢复日志：消息固定为 `broadcast request`，业务属性仅输出固定枚举 `role`（`server`/`client`）、`transport`（`http`/`grpc`）、`operation`（`Push`/`Multicast`/`Broadcast`/`unknown`）、`result`（`ok`/`error`/`panic`）与 `duration`，不输出请求载荷、错误原文、reason、panic 值或堆栈；恢复仍返回 `recovery.ErrUnknownRequest` 并保持原中间件顺序、原错误链、gRPC 尾部报告与排空计数。直连地址与准入拒绝位于日志中间件之前，不产生该类请求日志。Kratos 监听/发现日志与 OTel span 属于框架及追踪边界，不在请求日志脱敏范围内。

正式路由管理器不启动缓存清理任务。单推直接查询，公开多播用一次完整名单查询，广播将颜色和 SID 写入消息后发往 `gate.broadcast.message`。服务进程内三条路径都会保留原始错误链。当前 Janus 未接入旧的 Redis 订阅路径，发布仅限公开内容，不能依靠该通道向在线玩家可靠送达。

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

### 直连网关全服公开广播（R52）

默认未设置 `PANTHEON_BROADCAST_GATES` 时，全服 `Broadcast` 继续沿用原 Redis `gate.broadcast.message` 发布路径，`Push` 与 `Multicast` 不受影响。设置 `PANTHEON_BROADCAST_GATES` 后（显式空值、空白或非法配置在启动阶段直接拒绝），须配置 `1..16` 个去重、规范的受信静态 `IPv4:port` Janus 网关地址；`Broadcast` 仅经 Broadcaster 原授权 gRPC 入口逐网关直连调用 Janus 既有 gRPC `gate.service.push.v1.PushService/Push`（禁用自动重试与代理、单网关有界超时、按配置顺序各调用一次），**不重试也不回落 Redis**。启用期 HTTP `POST /broadcast` 在直连地址名单（403）与准入（503）之后明确返回 **HTTP 501 Not Implemented**，避免丢失每网关回执；HTTP `Push` 与 `Multicast` 保持不变。

- **冻结全服公开公告契约**：直连模式下仅放行单条公开公告包，调用任何网关前先校验 `color`（`^[a-z][a-z0-9-]{0,31}$`）、`sid`（正 `int64`）与唯一 `PushBody`（冻结下行模块与消息号 `mod=7`、`seq=1`，不与现有模块及握手冲突；`obj=0`、`data_version=0`；`data` 为 `1..1024` 字节合法 UTF-8 纯文本且不含控制字符），不符合时直接返回 `InvalidArgument` 且零网关调用。向 Janus 发出的出站元数据仅携带单值 `x-pantheon-color` 与 `x-pantheon-sid`，不透传转发头。
- **每网关回执与正式客户端**：按 Janus 返回与尾部元数据（`x-pantheon-queued`、`x-pantheon-failed`、`x-pantheon-rejected`）逐网关归类为六态之一：`queued`、`empty`、`partial`、`failed`、`rejected`、`unknown`（任何缺失、多值、格式异常、与 `pushed` 矛盾或传输/超时/未明示拒绝的错误均判为 `unknown`）。Broadcaster gRPC `Broadcast` 在尾部元数据返回 `x-pantheon-gates`（配置网关数）与按配置顺序逗号分隔的 `x-pantheon-results`；全部为 `queued` 或 `empty` 时返回 OK，任一网关为 `partial`/`failed`/`rejected`/`unknown` 时返回非 OK 且保留尾部报告（不统包吞掉单网关结果）。正式客户端 `pkg/client/broadcaster.Publisher` 保留既有 `Broadcast` 兼容并新增 `BroadcastWithReport` 解析并校验尾部与 RPC 状态一致性，缺失、损坏或矛盾时返回 `downlink.ErrUnavailable` 且不重试；队列接收仍不承诺终端已读或可靠送达。
- **演示与回退**：`app/broadcaster/cmd/broadcastdemo`（产物 `roma-broadcast`）保持无参默认演示不变，新增环回专用子命令 `--downlink <ip1:port1,ip2:port2>`（通过正式 `NewGRPCServer`、`GateDispatcher` 与 `Publisher.BroadcastWithReport` 发送公告并核对 `queued,queued` 后单行输出 `DOWNLINK_SENT`）与 `--downlink-partial <ip1:port1,ip2:port3>`（核对非 OK 与 `queued,unknown` 且无重试后单行输出 `DOWNLINK_PARTIAL`）。启用与回退须严格遵循顺序：回退时先关闭 Broadcaster 直连发送（取消 `PANTHEON_BROADCAST_GATES` 或回退版本）并确认不再向网关发直连广播，再关闭 Janus 侧接收。

## Player 不依赖广播客户端

Player 在绑定流上发送私有更新。启动时不再为未使用的发布路径建立 Broadcaster 连接，Redis 仍参与依赖检查。其他服务需要公开发布时使用 `pkg/client/broadcaster`。已移除旧 Go 类型 `PushRepo`、`WorkerBroadcaster` 和管理器的 `Pusher()`。调用 `life.NewManager` 时去掉原第三个参数，Player 内部 `core.NewManager` 去掉原第四个参数。存档和线上消息不变。

## 多地址 etcd 注册（R50）

Player、Room 与 Broadcaster 继续沿用现有 YAML `endpoints` 数组，经由 `pkg/ownership.NewRegistryClient`（内部调用 `ParseRegistryEnv` / `ParseRegistryConfig`）构造禁用自动重试的 etcd 客户端，并在 `ownership.StartForSlot` 与 `pkg/admission` 注册器中执行同一集群约束：

- **配置与兼容**：未设置环境变量 `PANTHEON_ETCD_CLUSTER_ID` 时保留旧单地址兼容（仅允许 1 个非空地址，拒绝 0 个或多地址）。设置 `PANTHEON_ETCD_CLUSTER_ID` 后（含单地址），显式空值、零值、前导零或非十进制正 `uint64` 均拒绝；`endpoints` 须满足 1..16 个去重地址，沿用 Janus `host:port` 语法（合法公网/内网全局单播 IP 或小写 DNS 标签，拒绝环回地址 `127.0.0.1`、`::1`、`localhost`、非规范写法及端口越界）。跨服务与 Janus `PANTHEON_GATE_CLUSTER_ID` 共用同一受信 etcd 集群 ID。
- **启动预检与运行期护栏**：客户端构造配置有界 `DialTimeout`（3s）以约束认证等建连路径；在 `StartForSlot` 首次 `Grant` 之前对全部配置地址执行有界 `Status` 预检，任一地址超时或 `Header.ClusterId` 不一致时直接失败且零租约、零写入。后续准入、`Grant`、建档与发布 `Txn`、`Alive`、`KeepAliveOnce`、`TimeToLive`、探针轮转、摘除与 `LeaseRevoke` 均在写前与响应后校验 `Header.ClusterId` 与客户端地址/活动连接未漂移（`sameTarget` / `BoundTo`），发现端点漂移立即失权并停止接纳新请求，避免向计划外地址写入，同时禁止对结果未知的写事务盲目重放。同集群单地址失效时由 `clientv3` 原生切换至剩余健康地址，boot 租约与注册租约以原租约 ID 继续续约与退场；租约丢失或地址漂移立即触发围栏退出。
- **离线验证与回退**：独立离线演示入口位于 `cmd/romaregistry`（编译产物 `roma-registry`，无参数运行，成功末行输出 `ROMA_REGISTRY_OK`，失败或传入参数非零退出），使用两个环回 TCP gRPC 服务仅模拟 etcd 后端，经生产配置解析、`StartForSlot` 与 `admission.NewRegistrarInDir` 真实演练混集群零写入拒绝、单节点失效原生切换与租约续期、以及运行期地址漂移围栏。如需回退至单地址模式，须先按正常流程排空并等待旧租约释放、由运维清理残留 `/pantheon-local/pending/` 后再切回单地址配置或回退至 Roma 基线 `6c76a2e`。

## 结算自动兑现（R51）

支付结算自动兑现由环境变量 `PANTHEON_PAYMENT_DELIVERY` 显式开关控制（未设置或 `0` 关闭，`1` 开启，其他值启动拒绝），默认关闭，仅覆盖已核验新成交订单的背包自动兑现流程，不回填历史订单，不改动 PvP、旧管理订单接口或 `projection.delivered`，也不接入或宣称已有真人支付。

- **范围绑定与正式接入**：`settlement.Init` 显式建表；`settle` 在 `payment_intents → orders + settlement_outbox` 成功同一事务中，启用开关时写入独立待发队列并原样冻结 `scope/store/trans_id/uid/product/cents/prize` 内容（即使已核验新成交的 `Prize` 含零值或异常数量也冻结原值，兑现期不再重算，也不通过改表自动换奖）。Player 服务端在正式 Wire（`app/player/internal/app/user/gate/biz.NewDeliveryStore` + `ProvideUserUseCase`，保留 `NewUserUseCase` 签名并通过 `SetDeliveryStore` 注入）中校验 `PANTHEON_PAYMENT_DELIVERY` 与 `settlement_scope`（`profile`/`color`/`mongo.database`）绑定后才开启兑现。
- **单键串行与不可变持久化证明**：兑现仅在既有 `life.Worker` 单键串行内执行，UID 始终取实际玩家对象 `ctx.User().ID`，每次操作先校验本地 ownership token 有效（`DeliveryValid`），禁止失权后发起外部请求。登录先独立生成 `SCLogin` 回包再静默执行兑现，用户看到的登录返回为本轮兑现之前的状态；在线周期兑现挂在 `life.BuiltinEventFuncs.RegisterSecondTickTail`，严格位于所有常规秒级回调（含库存恢复与通知）之后，避免同轮泄露未保存余额。
- **整单预检、原子静默入包与下一轮确认**：仅合法正数库存道具（正数已配置道具 ID、正数且 ≤ `MaxInt64`）实际可兑现；若冻结 `Prize` 含零值、非法道具或异常数量，或任一项满仓溢出，待发整单均不进背包、原样保留待发（不拆单、不截断、不改表自动换奖、不脏标、不推送）——满仓溢出待容量恢复后按单整单重试，含零值或异常数量的待发单会阻塞同玩家后续订单并须停写排空后人工对账处理。全部预检通过后一次静默写入 `Storage`（不触发推送、不新增发奖通知与同步解锁通知），在内存记录 `DeliveryPending` 并调用 `ChangedImmediately`，完全交由既有 Worker 在事件末尾执行带 token/version CAS 的快照持久化；本轮不推送、不 ack、不引入同步 checkpoint。只有 CAS 保存成功或重载读取到不可变 `DeliveryReceipt` 后，下一轮（含换主后的新主）才按原证明核对 PG（`Get`）并执行幂等 `Ack`；PG `Ack` 结果未知时，下一步由 Worker 复验写权有效后再重读 PG（`Get`）核对；普通保存不得改写历史证明，未确认、冲突或未知时禁止推进下一单，持久化确认后的新库存通过现有正式查询或下次重新登录查看，无新增发奖通知。
- **回退约束**：回退至关闭开关或旧版前，须先停写排空玩家 Worker 并对账，保留待发队列与 Mongo 持久化证明标记，禁止新旧版本混用。

## 正式启动配置错误分类与日志保护（R57）

Player、Room、Settle 与 Broadcaster 四个正式入口共用 `pkg/startup` 执行一次性配置快照读取与启动错误收敛：

- **一次性同步快照与零后台 Watch**：`startup.LoadSnapshot` 通过内部同步一次性 `snapshotConfig` 直接调用各 `config.Source.Load()`（保留既有 `env → file` 覆盖顺序、深合并、占位符解析、普通结构体与 protobuf 扫描以及 Room `newRoomEnvSource` 精确过滤 `PANTHEON_GUILD_MONGO_SOURCE`/`PANTHEON_GUILD_UUID`），绝不调用 `config.New` 或 `Source.Watch()`，彻底消除后台 watcher 协程与恢复日志后的迟到输出；被占位符引用的显式 `null` 在 `Load` 阶段立即报错归类为 `config_load`（不静默回退默认值）。`startup.LoadSnapshot` 在静默默认 `slog` 与标准库 `log` 期间完成 `Load → Scan → Close`（跳过 `nil` target）并恢复原日志；`startup.SnapshotSource` 仅作为兼容入口保留；Player `PANTHEON_SCHEMA_MODE=init` 仅扫描 `Bootstrap` 最小配置，不新增 `Registry` 依赖。
- **固定阶段分类与零原值输出**：启动参数使用 `flag.NewFlagSet(..., flag.ContinueOnError)` 丢弃原始 flag 诊断，参数错误输出固定 `stage=arguments` 并退出 `2`；配置及依赖启动失败直接向 `stderr` 输出单行 `<service> startup failed stage=<stage>`（覆盖 `mode`、`config_path`、`config_load`、`config_scan`、`config_close`、`config_required`、`schema_init`、`schema_verify`、`dependency_init`、`lifecycle`、`startup_panic`）并以非零状态退出，不泄露配置原值、DSN、路径或底层驱动错误。
- **建连前必填校验、第三方客户端日志隔离与延迟开闸**：Player 与 Room 在 `schema.Verify`（及 Player `schema.Init`）之前完成必填配置校验；Settle 在 `pg.NewPool` 之前完成快照读取及 PostgreSQL/scope/开关/证据库配置校验，同时保留既有业务 `report(err)` 分类。`startup.InstallSafeRedisLogger` 在首次使用 Redis 前一次性替换 `go-redis` 独立 `stderr` 日志为固定安全摘要（经 `slog.Default()` 路由，不在并发中切换全局 logger）；`pkg/ownership.NewRegistryClientWithConfig` 为 etcd `clientv3` 显式注入 `zap.NewNop()`，避免独立 `stderr` 输出端点或建连原文。`xlog.Init` 产物经 `startup.InstallGatedLogger` 包装为受原子门控的 `logger`（同步覆盖直传 `initApp` 的句柄、派生子 logger、默认 `slog` 与标准库 `log`），直至 `newApp` 末尾 `kratos.AfterStart` 联合核验内层 `registrar.Register` 实际成功（经 `startup.ObserveRegistrar` 观测）、启动上下文未取消（`ctx.Err() == nil`）、准入无失败（`gate.Err() == nil`）且节点未退场（`node.Valid()`）后才调用 `startup.OpenRuntimeLogs()` 开启运行期正常日志；注册失败、取消/退场竞态及失败清理期间全程静默。`gamedata.Load` 与启动期未预期 panic 分别收敛为 `stage=dependency_init` 与 `stage=startup_panic`。

## 公告、公会正式协议登记与 Mercury 正式客户端接入（R58）

顶层 `api/api-client` 正式登记 `ModuleID.Announcement=7`、`ModuleID.Guild=8`、`sequence/announcement.proto`（`AnnouncementSeq.PublicNotice=1`）与 `sequence/guild.proto`（`GuildSeq.GuildCreate=101`、`GuildApply=102`、`GuildApprove=103`、`GuildDetail=104`），并附权威正反报文样例 `docs/client-frames.{json,md}`。`roma/api/client` 子模块 gitlink、`Packet` 线格式及 `1..6` 模块生成物保持不变；`roma/tools/packet.py` 扩展为仅定向覆盖四组契约产物（`packet`、`module`、`sequence/announcement`、`sequence/guild`），`--check` 逐字节核验 `janus` 与 `roma` 两端产物，`--client <app>` 在临时工作区覆盖全部四份权威 `.proto` 后再生成以防全量再生成丢失增量。

- **共享线协议校验（`pkg/clientwire`）**：`pkg/downlink` 与 `app/room/internal/guild` 对齐新生成枚举；`pkg/clientwire` 统一校验 `mod=7, seq=1` 公告包（禁压缩/分片、`Ver=0`/`DataVersion=0`/`Obj=0`/`RouteId=0`/`Index=0`/`ConnId=0`、`1..1024` 字节合法 UTF-8 无控制字符）及 `mod=8, seq=101..104` 公会请求/回复头与二进制载荷（`Ver=0`/`DataVersion=0`、版本号、业务码 `0..6`、角色与可见性、正数 `(UID, SID)`、无重复无交叉、零尾随字节，并结合当前 `UID`/操作/审批目标核验成功回复业务不变量，保留合法幂等创建、申请与审批）。
- **Mercury 正式收发与无全局配置公开门面（`mercury/internal/worker`、`mercury/internal/task/guild`、`mercury/client`）**：
  - `Worker.decode` 在通用 `decompressPacket` 之前直接拒绝 `mod=7`/`mod=8` 的压缩、分片、非零 `Ver`/`DataVersion` 及非法载荷；发包前即拒绝已停止状态及 `CSIndex` 溢出/非正（强制 `Index > 0`）；`task.LogCS`/`LogSC` 对 `mod=7`/`mod=8` 绕开 protobuf 解码日志。
  - `Worker.exchange` 将总等待期限移至接收循环之外，并在进入等待、收到报文及回调返回后均复核总期限与停止状态，避免回调超时后因 `select` 随机分支仍误返回成功；连续插播的合法 `mod=7` 公告按到达顺序存入有界最近历史（默认保留最近 64 条，支持 `NoticeLimit` 配置）并触发非阻塞回调、旧 `1..6` 推送继续经 `codec.IsPushSC` 透传，均不重置总等待期限；非推送响应严验 `Mod`/`Seq`，旧分片请求保留首片 `Index` 关联语义，公会响应严验正 `Index`/`ConnId`/`RouteId`/`Obj` 关联。
  - 公会四任务显式要求正 `guildID`（绝不回退会话 `UID`）；外部公开门面 `mercury/client` 注入 `xnet.Session` 与 `xnet.ClientDialog` 复用正式 `Worker.Exchange` 与空闲显式公告接收 `ReceiveNotice`，不依赖全局 `core.BootConf()`/`AppConf()`。`OnNotice`/`OnPush` 回调在无锁状态下同步触发且不可阻塞，同一 `Client` 上的并发或重入请求/接收调用立即返回 `client.ErrBusy` 以避免死锁。
- **独立包离线验证**：`roma-room --mercury` 从 `stdin` 读取两条 LF 结尾小写十六进制完整公告 `Packet`，在进程内内存仓上直连真实 `guild.Runtime`，通过两个正式 `mercury/client.Client`（UID `17`/`18`，目标公会 `72`）完成四操作、连续公告与旧推送交错交付及错误关联/畸形帧拒绝断言，末行输出 `MERCURY_OK`。`build.py` 复制四份权威 `.proto` 与 `docs/client-frames.{json,md}` 到 `roomdemo/contract/` 并写入 `SHA256SUMS`；`python3 -B roomdemo/run.py --mercury` 将 `contract/docs/client-frames.json` 送 `janus-room --client-frames`，校验后仅转发两条公告包给 `roma-room --mercury`，末行输出 `MERCURY_OK`。回退时直接切回基线 `ecdf17c`。

## 支付异常订单只读诊断与奖励静态预检（R59）

- **商品奖品静态预检（`gamedata.validateRechargeProducts`）**：在 `gamedata.Load` 完成 `ResourceItem` 查重与 `RechargeProduct` 重复 ID 校验后，按稳定顺序静态校验每条商品具备正 `ID`、非空 `Prize`、全部道具 `ID > 0` 且在 `ResourceItem` 中存在、数量非零且不超过 `min(MaxInt64, item.Max())`。任一异常中止加载并沿用原有全局重置与重载恢复语义；不修改历史已冻结订单，不改变升级语义。
- **只读诊断单入口（`pkg/settlement.InspectDeliveryStatus` + `app/player/cmd/settle` `delivery-status`）**：接收严格 JSON `{uid}` 或成对 `{uid, store, transaction}`，在 `validateSettleBootstrap` 与 `execute` 两处均绕过 `PANTHEON_PAYMENT_DELIVERY` 开关、不调用 `OpenDelivery`/`Init`、不连接 MongoDB；在单一 `REPEATABLE READ READ ONLY` 事务中仅以 `SELECT` 访问 `settlement_scope` 与 `payment_deliveries`，校验作用域与跨 `UID` 隔离，坏队首不遮挡后单，本地 `defer recover()` 容忍缺/坏目录表（降级标 `catalog_checked=false`/`pending_catalog_unknown`），有效已兑现证明不被现行目录变更否定，绝不推断背包容量、绝不输出原交易号/敏感字段/原错、绝不执行 `Ack`/跳单/修库。
- **无 PG 演示与私有临时 PG 验收**：`app/player/cmd/playerdemo` 的 `roma-player --delivery` 在原有兑现与幂等核对后复用正式 `settlement.DiagnoseDeliverySnapshot` 验证毒单/坏队首不遮后单、有效证明、证明冲突、缺表降级与跨 UID 隔离并输出 `DELIVERY_DIAG_OK` 与 `DELIVERY_OK`；源仓 `-tags=localpostgres` 使用纯 `SELECT` 角色与私有临时 PostgreSQL 19 实测 `settle delivery-status` 与零写入。详细说明见 [settlement.md](settlement.md#支付异常订单只读诊断r59)；源码回退至基线 `83dd4b3`。

## Room 解除无用全量配置表依赖（R60）

- **入口解耦与兼容边界（`app/room/cmd/server/main.go`）**：Room 与同宿公会域不消费 `gamedata`，正式入口移除唯一的 `roma/gamedata` 导入、`loadGameData` 及 `serveRoom` 内的表加载调用与参数透传；保留 `-gamedata` 命令行参数及 `filepath.Abs` 基础路径校验（不访问磁盘目录）以兼容既有启动脚本与容器参数，不新增启动开关、不跳过 `schema.Verify`，原有配置快照、必填项与 etcd 校验、`PANTHEON_SCHEMA_MODE=init` 拒绝、注册、公会环境变量过滤与 `/readyz`/`/guild-readyz` 保护全部保持不变；Player、`settle` 与 `gamedata` 加载校验不变。
- **离线双证与回归保护**：源仓测试通过 `go list -deps` 断言 `./app/room/cmd/server` 零 `gamedata` 传递依赖且 `./app/player/cmd/server` 仍保留该依赖；随包 `tools/roomdemo/startup_check.py`（纯 Python 标准库离线）对真实 `startup/room` 执行双证——核验 `room` 二进制不含 `roma/gamedata.Load`/`main.loadGameData`/`roma/gen/gamedata` 符号且阳性对照 `player` 二进制必含 `roma/gamedata.Load`，同时以有效单端点 etcd 配置且缺 UUID 实跑省略、合法、空、缺失与坏奖品五类 `-gamedata` 场景均精准落入建连前 `stage=schema_verify` 且保留 `-h`/错参/坏配置/模式分类保护。源码回退至基线 `aec8a00`，独立包异常时另建空目录整体回退至 R59 独立包（`roomdemo-r59-darwin-arm64.tar.gz`）。

## 商品价格与平台 SKU 启动边界对齐（R61）

- **静态预检范围对齐（`gamedata/recharge_product.go`）**：在 `validateRechargeProducts` 保持重复 `ID` 优先校验（允许不同内部 `ID` 共享相同 `ProductID`）与正 `ID` 检查后、`Prize` 检查前，直接以 `uint64` 比较校验每条商品的 `ProductID` 与 `Price` 均处于 `1..math.MaxInt64`（与运行期 `VerifyRecharge` 完全对齐），拒绝 `0`、缺省零值与 `> math.MaxInt64`（如 `2^63`），报错包含 `RechargeProduct ID=<id>` 与越界字段名及原值。
- **既有契约保留与回退**：沿用加载失败同步清空 `gamedata` 与 `gen/gamedata/base` 双层全局及修复后重载恢复语义；不改生成代码、Room 入口（保 R60 解耦不回归）、`VerifyRecharge` 运行期防线、历史已冻结权益、升级不发奖与 20 次独立抽合并语义。源码回退至基线 `e46c7a4`，独立包异常时另建空目录整体回退至 R60 独立包（`roomdemo-r60-darwin-arm64.tar.gz`）。

## `settle purchase` 坏表分类与异常订单纯只读核对（R62）

- **专用固定阶段 `stage=catalog_load`**：`pkg/startup` 新增 `StageCatalogLoad = "catalog_load"`；`app/player/cmd/settle/payment.go` 在 `payments.verify` 原位将 `gamedata.Load(dir)` 封装为 `loadPurchaseGameData(dir)`（局部静默日志并 `defer recover()`），同时在 `app/player/cmd/settle/main.go` 仅对返回 `StageCatalogLoad` 的连接池清理局部静默并恢复日志（其他路径不变），使配置表缺失或非法时 `stderr` 精确输出单行 `settle startup failed stage=catalog_load`（退出码 `1`、`stdout` 空、零路径/DSN/堆栈泄露），明确区分 PostgreSQL 故障（`stage=dependency_init`）与未预期 panic（`stage=startup_panic`）。此时保持订单原状态不变（仅原 `pending` 仍为 `pending`），原有订单状态优先（`cancelled`/`arbitration`/`conflict`/`not found`）、验票、写事务及 `delivery-status` 缺/坏表降级保持不变。
- **纯只读人工核对与回退**：`docs/settlement.md` 与随包 `SERVICES.md` 补齐基于 `delivery-status`、`order` 与 `entitlement`（仅返回 JSON `product_id`/`cents`/`prize`，内部校验摘要且不输出摘要值）的纯只读人工核对步骤、各自真实 PostgreSQL `SELECT` 表权限、`frozen_ok`/`proof_valid` 区分与停手条件（不推断背包、纯只读核对不执行停写或排空，如需隔离另走运维审批，严禁跳单/`Ack`/盲重试/改库）。源码回退至基线 `b8aea27`，独立包异常时另建空目录整体回退至 R61 独立包（`roomdemo-r61-darwin-arm64.tar.gz`）。

## 旧 `mercury/cmd` CLI 启动错误保护（R64）

- **收敛旧独立 CLI 而不扩编业务**：旧独立入口 `mercury/cmd/main.go` 改用独立 `flag.FlagSet`（保留 `-conf`/`-gamedata` 默认值与 `-h`/`--help` 退出 `0`，错参/多余位置参数报 `stage=arguments` 退出 `2`）并复用 `pkg/startup` 执行静默一次性快照读取（同时扫描 `Bootstrap` 与 `Secret`，保留 `env → file` 顺序）、必填与边界校验（含非空网关地址、`first_uid + worker_count - 1` 防 `int64` 溢出、兼容 `server_id=0`、正数心跳与工作间隔及非空密钥项），随后**先局部保护 `gamedata.Load`（`stage=catalog_load`）再执行 `security.Init`（`stage=dependency_init`；两者皆坏优先报 `catalog_load`）**，全部通过并恢复日志后再初始化 `xlog`/`core` 与原 Workshop 及信号处理。启动失败仅向 `stderr` 输出精确单行 `mercury startup failed stage=<stage>`（`stdout` 空，零路径/密钥/堆栈泄露）；与 R58 公开门面 `mercury/client` 及 `run.py --mercury` 保持明确区分，不新增业务命令或启动绕过开关。
- **随包离线自检与回退**：`tools/roomdemo/build.py` 追加构建真实 `roomdemo/startup/mercury`，`tools/roomdemo/startup_check.py` 在保留既有七服务与 Room 双证外零外连、零有效凭据覆盖 `mercury` 帮助、错参、缺配、坏 YAML、类型错 `label`、缺项/边界、坏表（`catalog_load`）与合法表坏密钥（`dependency_init`）。源码回退至基线 `10ffc29`，独立包异常时另建空目录整体回退至 R63 独立包（`roomdemo-r63-darwin-arm64.tar.gz`）。

## `mercury/client` 发送后失同步保护（R65）

- **单连接协议状态与首错双判别（`mercury/internal/worker`、`mercury/client`）**：以单条连接对应的 `Worker` 为界，原子持有首次失同步错误并公开 `client.ErrDesynced`（同 `worker.ErrDesynced`）。发送前校验失败（非法参数、路由/封包校验、分片序列检查、索引范围）、实际进入 `dialog.Send` 前复核到取消或停止、空闲 `ReceiveNotice` 超时或取消，以及关联、解码与业务语义校验全部通过的合法非零业务拒绝（码 `1..6`）均**不标记失同步**，允许继续复用；并发或回调重入继续保持 `client.ErrBusy` 快速失败。
- **进入 `dialog.Send` 后的失同步阻断**：一旦进入 `dialog.Send` 后写出错，或在取得关联、解码与业务语义校验全部通过（`done == true && err == nil`）的匹配回复之前发生超时、取消、停止、断流、解码失败、关联错位或载荷/业务不变量校验失败（含 `done == true` 但校验返回错误；插播公告与旧推送均不充当匹配），`Worker` 立即永久锁存首错，首次返回错误同时满足 `errors.Is(err, client.ErrDesynced)` 与原错 `errors.Is` 判别；后续全部四个公开公会操作及 `ReceiveNotice` 在接触传输与推进 `CSIndex` 前即拒绝并返回锁存错误，做到零发送、零接收且不吞旧包。空闲 `ReceiveNotice` 遇到断流、坏帧或非公告非推送意外包亦标记失同步。不改动分片发送、旧 `Worker.Run` 模式或既有协议线格式。
- **恢复原则、演示与回退**：调用方收到 `client.ErrDesynced` 后必须废弃当前连接与 `Client`，另建新连接与新 `Client` 按原公会 ID 调用只读 `GuildDetail` 查证状态，严禁在结果未知时自动重发写操作。`roma-room --mercury`（经 `python3 -B roomdemo/run.py --mercury` 调用）新增真实 `guild.Runtime` 写入成功但回复丢失的保护与换连恢复演示（传输适配器不承担产品逻辑），确认零重复写入并保持 `MERCURY_OK`。源码回退至基线 `cc88426`，本地独立包异常时另建空目录整体回退至 R64 独立包（`roomdemo-r64-darwin-arm64.tar.gz`）。

## 统一服号 `PANTHEON_SID` 与跨服隔离（R73）

Player 与 Room 正式服务在启动阶段通过 `pkg/startup.ServerIDFromEnv`（`ResolveServerID` / `ParseCanonicalPositiveSID`）固定逻辑服号 `PANTHEON_SID`：未设置时默认 `1`，显式设置（含 `"1"`）必须为无符号、无前导零、无空白的规范正十进制 `int64`，非法值在 `schema.Verify`/`schema.Init` 之前即以 `stage=config_required` 拒绝启动；不改动四仓协议、子模块依赖或 `UID` 主键。

- **原始元数据单值校验（Probe 之后）**：Player 与 Room 隧道均在 `ownership.TunnelProbe` 之后调用 `ownership.ParseIncomingSID(stream.Context())` 直接校验原始 gRPC 入站元数据 `x-md-global-sid`（严格单值且为规范正 `int64`，拒绝缺失、重复头、零、负数、前导零与带符号写法），不破坏无 SID 的探针流。
- **Player 与普通 Room 本服隔离、公会同色共享保留**：Player 隧道与普通 Room 隧道要求入站 SID 等于本服固定 `PANTHEON_SID`，跨服直接返回 `codes.PermissionDenied` 且不发送重定向（零 `Acquire`、零写入）；同服他节点持权仍保留原有 `OwnedError` 重定向。Room 承载的共享公会分支（`mod=8`）保持同色任意规范正 SID 可访问，跨色返回 `codes.PermissionDenied`，关闭公会仍返回 `codes.FailedPrecondition`（`"guild disabled"`）。
- **Player 冷热路径与存档兼容**：保留版本 `0` 初始化占位（`version: 0, sid: 0, initializing: true`）及 CAS 语义，新生档首存写入本服 `SID`；已提交正 `SID` 存档拒绝跨服加载，历史旧零档（`version > 0, sid == 0`）仅允许在本服 `1` 兼容加载，在其他服号下冷载返回 `ownership.ErrWrongServer`（隧道映射为 `PermissionDenied`、无重定向）并立即释放写权（释放结果未知时按原规则退场并计入 `DrainReport.Unknown`）。热连接通过 `life.Manager.SetConnectGuard` 在 `Worker.attach` 持锁期间先复验上下文与持久对象 `SID` 再替换会话，错服连接不会关闭或打断已有有效会话与在途发货。
- **兼容包装与演示注入**：保留既有 `core.NewManager`、`player/intra/service.NewTunnelService` 与 `room/intra/service.NewTunnelService`/`NewGuildTunnelService`（默认服号 `1`），新增 `core.NewManagerWithSID`、`player/intra/service.NewTunnelServiceWithSID` 与 `room/intra/service.New*TunnelServiceWithSID`；`player/intra/service.NewTunnelService` 自动继承 `mgr.ServerID()`，演示入口通过 `startup.ServerIDFromEnv()` + `core.NewManagerWithSID` 即可走完正式校验链路。
- **Mercury 模拟客户端握手对齐**：`mercury/internal/worker` 在 `NewWorker` 读取 `App.ServerId` 并统一规范化（`0 → 1`，正值原样保留，负值沿用启动拒绝并在握手路径兜底拒绝），使签发 `AuthToken.ServerId`、`CSHandshake.ServerId` 与本地 `xnet.Session` 共用同一正 `SID`；`AuthToken.Location` 固定为 `1`（对齐 Janus 模板默认 `label.zone: 1`，本版不扩展 `conf.proto` 的 Zone 配置），保留原 UID、`Color`、加密及 `StatusAdmin` 语义（`ADMIN` 仍由 Janus 拒绝，不降级伪装）。
