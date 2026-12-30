# 大厅、房间与单键接管

## 客户端身份与入口

通过 Janus 登录时，客户端将已认证账号的数值 UID 与 Player 返回的 `xid.EncodeID(uid)` 核对。Room 的创建者和成员使用规范十进制字符串，成员表以数值 UID 为键。客户端分别核对各自表示，重连后重新登录并读取房间详情。仅凭显示 ID 不能取得操作权限，玩家资料也不能证明房间成员资格。

玩家的房间命令走 Janus 的 Room 隧道。开发 HTTP 不再注册缺少隧道绑定的 `/room/*` 玩家操作。管理查询保留 `GET /admin/rooms/{id}` 和原有准入限制。

## 一条请求的归属

玩家 17 从网关 A 申请加入 72 号房。房主 82 从网关 B 同意申请。两条连接的身份分别是 17 和 82，路由字段都为 72，审批消息中的目标用户为 17。两个网关可能先连到不同实例。只有取得 72 号房写权的实例才能处理业务，两条请求按房间 ID 串行执行。不同连接之间以服务端实际执行顺序为准。审批先到会返回缺少申请，客户端需要刷新后再决定是否重试。

| 输入 | 取值来源 | 使用位置 |
| --- | --- | --- |
| UID | Janus 已认证会话 | 发起人和权限判断 |
| 模块 | Packet.mod | 选择业务域，当前支持 Player、Room 以及启用 `PANTHEON_GUILD=1` 时的 Guild（`mod=8`） |
| 目标 ID | Packet.route_id，字段 21 | 正整数，房间创建及其全部重试使用同一值。玩家模块固定使用会话 UID |
| 业务参数 | 例如 UserId | 邀请、批准、踢出时的目标玩家。非零 room_id 必须等于路由值 |
| 大厅列表 | route_id 为 0 | Janus 将目录请求转到内部键 1，响应使用 0 |

TCP/WS 连接和返回通道留在 Janus。内部隧道用 OID 和 Obj 传递规范化后的目标，不能从客户端 Obj 恢复身份。创建方在首次发送前生成正 int64 房间 ID，持久保存到本次创建完成。相同 ID、创建人、类型的重试读取当前状态。已关闭的 ID 永久保留墓碑。创建新房间需换 ID。账号可以参加多个房间。

## 连接与接管

同一环境和颜色的网关与 Room 要使用一致的服务名和可信 etcd 集群。不同环境、颜色分别使用独立 MongoDB 数据库与 Redis 目录命名空间。每次启动生成新的 `bootID`，在 `/pantheon/boots/{profile}/{service}/{color}/{bootID}` 注册进程租约，服务发现元数据携带 `pantheon.boot`。

`PANTHEON_SHARD` 和 `PANTHEON_SHARDS` 默认分别为 0 和 1。可用目标 ID 对总数取余选择优先节点。多个实例可以声明相同偏好，任一合格实例都能接管，启动和恢复不再读写永久分片键。

1. 每条内部流先发送无业务数据的 `Bind` 帧，带会话 UID、随机 Session、规范化 Obj 和首条业务的 Mod、Seq。列表使用内部键 1 和空令牌，不取得写权。列表和 1 号房间之间切换要重新建流绑定。
2. Room 按 ID 串行激活。其他网关访问已驻留的同一房间时复用激活。冷加载按 `spaces._id` 读取主节点多数确认的文档。若旧进程仍存活，返回 `RedirectBoot` 并结束流。只有已释放或经 etcd 线性一致查询确认旧进程消失的记录允许接管。网络错误、目录缺失和连接中断都不能证明旧主死亡。
3. 取得写权时按主键和完整旧令牌条件更新所有权，递增 epoch，继承更新后的业务状态。绑定成功返回令牌 `T = (epoch, bootID, activationID)`。业务房主仍由 `owner` 表示。普通请求缺记录返回 `NotFound`。已关闭的墓碑禁止接管，冷绑定返回 `FailedPrecondition`。
4. 每个请求分片都需要原 UID、Session、T、独立命令 ID、期限和摘要。先逐片校验去重，再合并业务体。分片响应沿用首片命令 ID。激活期间共用去重窗口，普通命令重复投递返回 `AlreadyExists`，有序读按下述序号判断。已签发的旧会话命令可在同代期限内完成，换代后必须拒绝。失权时停止发布业务结果。

## 写入与回收

创建绑定可按唯一键插入版本 0 的保留记录。此时详情和列表都不可见，只有合法创建能提交第一版。创建和关闭收到 MongoDB 多数确认后才能返回成功。相同创建人和类型可重试创建，同一代的房主可重试关闭。关闭清空参与记录并保留墓碑。

申请、邀请、批准、接受、离开和踢出属于暂显操作。首次修改后约 100 毫秒触发合并检查点，持续流量不会重置期限。每次保存核对主键、完整 T、未关闭条件和已确认的 version，成功只推进一个版本。排队和存储延迟可能延长确认时间。崩溃后暂显操作可能回退，重连、超时或业务拒绝后应刷新详情。游戏内资产变更走[独立结算](settlement.md)。

每实例最多保留 4096 个激活，每键最多接收 64 个并发操作，同时冷加载上限为 64。最后一条流断开后保留激活 30 秒。期间重连沿用原代，超时后先完成剩余检查点，再按 T 和已确认版本释放。正常停机先拒绝新请求，排空已接收操作后给最终检查点和释放共 10 秒预算。传输层停止期限为 3 秒。

### 热点详情与背压

每个房间激活独立保留两个窗口。通用窗口保护 30 秒内最多 8192 个命令 ID，含创建、成员操作、旧版网关的详情和逐帧登记的分片。普通、完整的新版详情使用网关签发的 `rd1:<Session>:<正十进制序号>`。每个 UID 和 Session 只保留最新准入序号与摘要，最后一次准入后保护 30 秒，最多 1024 个会话。等号同摘要返回 `AlreadyExists`，等号改内容或序号更小返回 `InvalidArgument`。允许跳号。列表、写入和分片不能使用此前缀。读仍需经过单键队列及到期检查点。每个激活最多同时接收 63 个详情读（含执行者），至少留出一个队列名额供其他操作竞争。

已核验的普通非分片命令触发保护时，网关收到关联原请求的 `System.ServerUnexpectedErr`，正文保留原模块和操作号。客户端应降低请求频率，避免立即重试。列表和分片仍可能结束隧道。断流、超时及其他系统错误均不能推断操作未执行。

| Msg | 未执行原因 |
| --- | --- |
| `room_command_window_full` | 通用命令窗口保护 |
| `room_read_window_full` | 有序读会话窗口保护 |
| `room_read_busy` | 详情并发额度不足，已接纳的序号仍有效 |

窗口满时不提前遗忘命令。为防止空出名额后重投同一被拒信封，两个窗口分别记住拒绝过的最晚截止时间。期限不晚于它的新命令或新读会话也会被保守拒绝。新读会话继承当时的限制，后续其他会话的拒绝不影响它。因此窗口拒绝不能精确推断当前占用数。升级先 Room 后网关，回退先排空新版网关。混合期间旧端仍按通用上限保护，排空后保留保护期内的原代记录。

收到失权结果后拒绝队列中的旧操作，取消定时任务，禁止停机补写和释放。结果未知时冻结该键，只查证原操作。查证预算耗尽则退役整个进程，停止续租和服务。发现系统暂不可用时仍拒绝业务。重启后使用新的 bootID，禁止复用旧代。

## 详情和目录

驻留房间的详情从内存读取，不访问 Redis，也无需向 etcd 或 MongoDB 查询归属。房主能看到申请与邀请，成员能看到成员名单，访客只能看基本信息。

大厅从 Redis 有序集合读取候选 ID，按主键逐个向 MongoDB 核实，跳过未完成创建、缺失和已关闭的记录，继续向后补齐。列表默认第 1 页、每页 20 条，最多 100 条。ID 补齐到 19 位并按字典序排列，避免浮点分数损失精度。跨请求分页不保证一致快照。

冷加载、创建及其重试会补登已确认的房间，关闭时移除目录项。驻留的开放房间每隔 60 至 90 秒错开修复一次，回调沿用原激活并复核写权。Redis 故障期间列表可能不可用，目录写入失败不会撤销已确认的业务提交。若整个目录丢失，未驻留的房间需按已知 ID 冷加载或恢复 Redis 备份。

## 公会独立域（Room 同宿）

公会作为独立业务域与 Room 服务同宿，仅限同一 `profile`/`color` 与全局唯一 `UID`。`SID` 是经 Janus 认证会话选择的正数服号，不作为权限凭据；同色不同 `SID` 玩家之间可跨服创建公会、申请入会、审批与查看详情。双端均需显式设置 `PANTHEON_GUILD=1` 才启用（未设置或为 `0` 时默认关闭，其他值或显式空白拒绝启动）。

- **独立域与同号隔离**：公会使用独立的 `GuildTunnelType`、独立的 `guild.actor.Group` 与 `ownership.Store`，沿用 Room 的 gRPC Tunnel、真实会话、`base.Link`、boot 挑选与重定向、guard、容量限制以及联合准入/排空/监听。Room（`spaces`）与 Guild 拥有独立状态空间，相同 ID（如同时使用 ID `72`）互不干扰。支持多绑定共享激活与最后一条流断开后的空闲释放及冷恢复。
- **冻结单帧协议（R53 首次冻结，R58 顶层/随包正式登记；既有线格式与 gitlink 冻结）**：R53 最初冻结该二进制单帧契约，R58 已在顶层 `api/api-client`（`d96efe8`）与随包 `roomdemo/contract/`（`packet/packet.proto`、`module/modules.proto`、`sequence/guild.proto`、`docs/client-frames.{json,md}`）正式登记 `ModuleID.Guild=8` 与 `GuildSeq`（`GuildCreate=101`、`GuildApply=102`、`GuildApprove=103`、`GuildDetail=104`）；既有 `Packet` 线格式、模块 `1..6` 及三仓全部 16 个子模块 gitlink 保持冻结不变。独立 Packet `mod=8`（不占客户端既有 `1..6` 或公告下行 `mod=7`），`seq` 固定为 `101`（创建）、`102`（申请）、`103`（批准）、`104`（详情），正数 `route_id` 为公会 ID，`Obj` 仅由 Janus 归一化，`data_version=0`，禁止分片与压缩（Janus 在解压前显式拒绝压缩、分片或未启用开关，绝不回落 Player），`isPush` 恒为 `false`。操作人 `UID`/`SID` 严格取自已认证会话。请求 `Data` 为严格 1 字节 `[0x01]`（`101`/`102`/`104`）或 9 字节 `[0x01]` + `target_uid`（`103`，8B 大端正 `int64`）。响应 `Data` 以 2 字节 `[0x01, code]` 开头（`0` 成功、`1` 禁止、`2` 冲突、`3` 已满、`4` 不存在、`5` 不可用、`6` 无效），非零 `code` 严格 2 字节；`code=0` 续接 `snapshot_version`（8B 大端正 `int64`）、`self_role`（1B：`0` 访客、`1` 会长、`2` 成员、`3` 申请中）、`member_count`（1B + 16B `uid`/`sid` 条目，会长居首）与 `applicant_count`（1B + 16B `uid`/`sid` 条目）。
- **业务规则与可见性**：玩家可加入多个公会；单个公会内 `UID` 唯一，最多 2 名成员（含会长）与 32 条待审申请，先提交批准者取得最后席位，满员后保留原待审申请但不可批准、拒绝新申请。同会长重复创建、已入会成员或重复待审申请、重复批准已入会成员均幂等返回现状且不写库；允许申请人离线时批准；当前无离开、解散、改职或推送通知。未批准申请仅会长可见，普通成员仅见成员列表，访客与申请人仅见自身状态。
- **所有权、持久化与故障恢复**：版本 `0` 仅作为不可见保留，创建握手断连不会建会，只有有效首帧提交成功才确定会长；非创建请求访问不存在或未提交 `v0` 记录时返回 `ownership.ErrMissing` → gRPC `NotFound "guild missing"` → Janus 本地回 `code=4`（绝不将未知系统错误伪装为不存在）。原有 Player/Room 主账号 `admin.pantheon`、`pantheon` 库（`user`/`spaces`）、`schema.Verify` 及其最小权限保持不变；`app/room/internal/guild` 的 `NewProduction` 保留原签名以核验原 `db.Name()` 仍为 `pantheon`，绝不用原客户端访问公会库。Room 正式入口在载入 Kratos 通用配置源去前缀前仅精确过滤 `PANTHEON_GUILD_MONGO_SOURCE` 与 `PANTHEON_GUILD_UUID` 两个原键（不修改进程环境，仅针对 Room 通用配置缓存与占位符展开，不宣称未枚举 `os.Environ`），无论 `PANTHEON_GUILD` 未设置、`0` 还是 `1` 均不进入 Room 通用配置缓存；未启用 `PANTHEON_GUILD=1` 时不解析这两项、不入通用配置缓存、不建立连接；启用后仅由 `guild.NewProduction` 专门读取并校验无 `mongodb://` 前缀的 `PANTHEON_GUILD_MONGO_SOURCE`（独立专用账号 `admin.pantheon_guild`，路径严格限定 `/pantheon_guild`，参数要求 `authSource=admin&replicaSet=rs0&readPreference=primary&readConcernLevel=majority&w=majority&retryWrites=false`，拒绝协议前缀、歧义重复参数与 `directConnection`，客户端内部强制 `retryReads=false`，禁止日志输出原始 URI 或底层错误）及 32 位小写十六进制 `PANTHEON_GUILD_UUID`。`NewProduction` 独立建立专用连接，在同一真实连接上先执行 `connectionStatus(showPrivileges)` 核验唯一认证用户 `admin.pantheon_guild` 及精确五项权限（仅 `pantheon_guild` 库 `listCollections` 与 `guilds` 集合 `find`/`insert`/`update`/`listIndexes`，严格拒绝多授、少授、越库或任何 DDL），再只读校验手工预置 `guilds` 集合的 `PANTHEON_GUILD_UUID` 与 `_id` 索引，随后承担业务读写；启动校验失败即时断开连接，正常停机持有至联合 `Drain` 完成后有界断开。完整初始化、专属授权与参数示例见 `tools/roomdemo/SERVICES.md`。写入结果未知时停止写入并清缓存，转入只读核对，禁止盲目重放。
- **专库独立健康与降级恢复（R56）**：启用 `PANTHEON_GUILD=1` 并通过启动校验后，`guild.Runtime` 启动单协程有界后台探活（周期 3s、单次超时 2s、新鲜度 10s），复用同一专用连接持续核验 `admin.pantheon_guild` 精确五项权限、`PANTHEON_GUILD_UUID` 与 `_id_` 索引；`health` 服务独立挂载 `/guild-readyz`（健康返回 `200`，未通过首次在线校验、探测失败、新鲜度过期、共享节点失权或停机返回 `503`；未启用公会时不注册该路径、不连不探）。专库探测失败或过期不触发共享 `ownership.Node` 退役，不牵连 Room `/readyz` 与同连接普通房间请求。未执行的新 `Bind`（含创建）因专库健康不可用被拒时，精确返回 gRPC `FailedPrecondition`（`"guild dependency unavailable"`），Janus 仅对该精确拒绝本地回 `code=5` 且不重试；已有有效绑定流在业务前与 actor 内复查健康状态，降级期间直接返回 `code=5`（`[0x01, 0x05]`），保持流和原有去重窗口、失权及未知写保护不变。探测恢复后仅放行仍持有效共享写权与有效令牌的请求，绝不解冻全局失权节点或 `ownership.ErrUnknown` 钉留键；停机 `Drain`/`Stop` 取消并等待探活协程退出后再断开专用连接，错误日志仅输出固定低基数原因。
- **回退顺序**：关闭或回退公会功能时，必须先停 Janus 侧 `PANTHEON_GUILD` 路由并排空核对在途请求，再停 Roma 侧 `PANTHEON_GUILD`，全程保留 `pantheon_guild` 数据库数据，禁止删库删表。

## 如何扩展

房间、公会、对局和地图区域都先定义唯一写入者，再明确哪些数据可以重建。每个业务域独立持有 actor.Group，业务键可以是单个 ID 或带域名的可比较结构。串行回调期间禁止回入同一个键。高频模拟、广播、跨域结算都不应阻塞成员队列。

| 模式 | 独立写入单位 | 领域额外规则 |
| --- | --- | --- |
| 大厅与房间 | 房间 ID | 已接入目录、创建、关闭、申请、邀请、批准、离开、踢出和详情 |
| 公会 | 公会 ID | 已按同宿独立域接入创建、跨服申请、离线审批与按角色裁剪详情（`mod=8`，`PANTHEON_GUILD=1`） |
| PvP 对局 | 对局 ID | 接入方实现帧序和输入去重，终局可调用 settlement.Service |
| 大世界 | 区域 ID | 接入方提供视野订阅、边界同步和实体交接。跨区迁移必须先冻结原写入者，再按所有权版本交接 |

设计参考 [Nakama 权威多人对局](https://heroiclabs.com/docs/nakama/concepts/multiplayer/authoritative/) 和 [Photon Fusion 兴趣管理](https://doc.photonengine.com/fusion/current/manual/advanced/interest-management)。本仓没有完整帧模拟或世界迁移实现。

## 验证

在 Roma 根目录运行以下命令。集成测试只连接隔离的临时实例。Mongo 和 Redis 使用随机测试库名和对应目录键，etcd 使用随机测试前缀。

```sh
go test -race -count=1 ./pkg/actor ./pkg/space ./app/room/... ./mercury/internal/{task,worker}
go test -run '^$' -bench BenchmarkResidentRoom -benchmem ./pkg/space
golangci-lint run --build-tags=integration ./pkg/space ./app/room/...
ROMA_ROOM_MONGO_ADDR=127.0.0.1:27017 ROMA_ROOM_REDIS_ADDR=127.0.0.1:6379 ROMA_ROOM_ETCD_ADDR=127.0.0.1:2379 \
  go test -race -tags=integration -count=1 ./app/room/internal/app/room/{admin,gate}/data ./app/room/internal/placement
```

从工作区父目录运行 `python3 -B verification/entity/pair/run.py` 和 `python3 -B verification/ownership/pair/run.py`，使用回环端口和内存仓验证双网关请求与换代。内存测试不能证明真实副本集、租约和目录恢复行为。

上线前用隔离实例验收双网关、竞争接管、写入丢回执、关房、重启和目录恢复。先停止旧写入者并排空，再启用新数据命名空间。保留旧数据时先备份并离线转换，核对版本和所有权字段，禁止新旧服务混写。回滚前隔离新写入者及其数据，再整体切回匹配的版本。

## 绑定内的推送

Player 在每条流的唯一发送循环分配正整数 Index，从 1 开始，达到 int32 上限即停止该流。推送的命令 ID 为空。普通响应保留原请求 Index 和命令 ID。Janus 按绑定校验连续序号，输出到客户端时将推送 Index 恢复为 0。实体消息不能走缺少写权的 Redis 广播。Room 目前只通过命令回复与读取详情确认成员变化。
