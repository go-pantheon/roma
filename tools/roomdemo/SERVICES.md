# 开发服务房间模式

`python3 roomdemo/run.py --service /path/to/service.json` 面向已部署的可信开发服务，使用两个已有账号完成登录、加密 TCP 握手、建房、入房申请、审批和双方重读。它与 `--inspect` 及全部 12 种本地模式（默认双人房间模式与 11 种显式本地模式）互斥，不能与 `--room`、`--idle`、`--player`、`--player-idle`、`--unlock`、`--admin`、`--inventory`、`--broadcast`、`--guild`、`--guild-health`、`--mercury`、`--sid`、`--multi-sid` 或 `--verbose` 同时使用。

此入口不部署服务、不初始化数据库、不注册账号，也不修改服务端配置。该流程不能替代实机或生产验收。

## 必需模块与边界

| 模块 | 服务名 | 职责 | 外部依赖 |
| --- | --- | --- | --- |
| `lares/app/account` | `lares.account.interface` | 提供 HTTP 登录接口 `POST /accounts/v1/username/login` | PostgreSQL（已初始化账号表结构）、Redis、etcd |
| `janus/app/gate` | `janus.gate.interface` | 提供加密 TCP 网关并转发房间请求 | Redis、etcd（发现 Player 和 Room） |
| `roma/app/player` | `roma.player.service` | 响应正式网关的就绪探测 | MongoDB、PostgreSQL、Redis、etcd 和游戏数据表 |
| `roma/app/room` | `roma.room.service` | 执行单键串行房间业务并维护目录 | MongoDB 副本集（`spaces` 集合与启动期 schema 校验）、Redis（房间目录）、etcd（注册与 `/pantheon/boots/...` 租约）；不依赖游戏数据表（正式 `/server` 仅保留旧 `-gamedata` 参数兼容，不读取目录） |

客户端只调用账号与房间业务。正式 Janus 的健康端点 `/readyz` 必须返回 200。网关检查自身注册以及 Player 和 Room 的探测结果，同时要求 Redis 发布探测有效才接受新握手。这条流程不发送 Player 登录、广播或公告请求。

## 服务端对齐条件

- Janus、Roma 与 Lares 使用同一可信、地址全寿命稳定的 etcd 集群，使用相同的 `label.profile`。Janus 的默认本地注册要求 `DEV`。两端的 `label.color` 与客户端 `color` 一致。分片总数 `PANTHEON_SHARDS` 必须一致，默认 1。每个 Room 实例的偏好分片 `PANTHEON_SHARD` 默认 0。
- Lares `secret.yaml` 中的 `token_key` 与 Janus `secret.yaml` 中的 `account_aes_key` 一致。Lares `label.zone` 与已有账号所属区一致。
- Janus `label.encrypted` 为 `true`。客户端 `client_key`（Ed25519 私钥 PEM）与 Janus `client_cert` 匹配。客户端 `server_cert`（X.509 证书 PEM）与 Janus `server_cert_private_key` 匹配且未过期。
- 客户端与 Janus 节点的系统时钟偏差在 `±5` 秒内（Janus 握手时间窗）。

### 当前 Janus 服务端注册限制

随包的开发服务客户端连接已部署的服务。未设置 `PANTHEON_GATE_CLUSTER_ID` 时使用以下本地契约。只改客户端地址或颜色不能改变服务端的注册条件。

- 网关只接受一个非空的 etcd 端点。注册时要求同一目标连接、有效租约和可确认的注册归属。
- 服务名为 `janus.gate.interface`，版本为 `v0.0.1`。实例 ID 由 26 个大写字母 A–Z 或数字 2–7 组成。元数据恰有六项，`svc` 和 `ver` 与服务名和版本一致，`profile=DEV`、`color=local`，`node` 为 `gate-a`、`gate-b`、`gate-c` 或 `gate-d`，`pantheon.boot` 等于实例 ID。
- 注册记录必须恰好包含下面六个不同的端点。将 H 替换为同一个规范单播 IP 地址。允许私网单播地址，不用主机名、回环地址、带区域标识的 IPv6 或 IPv4 映射 IPv6。IPv6 地址加方括号。

```text
http://H:8000
http://H:8100
grpc://H:9100
tcp://H:7001
ws://H:7002/ws
kcp://H:7003
```

公开目录单次登记遇到暂时连接错误，已生效的会话仍可继续操作。正式网关还会核对注册归属、Redis PING、Player 和 Room 的探测结果。仅 Redis 探测失败时暂停新握手和新绑定，原有效绑定仍可处理普通业务。整体不可用时，已连接的普通业务请求也会被拒绝。健康恢复只允许新请求，不能推定此前未确认的写入一定失败。排空或失去归属时不能靠恢复健康报告重新取得权限。

## 配置与账号准备

复制 `service.example.json` 为独立配置文件。文件必须是单个严格 JSON 对象，拒绝未知键、重复键、非规范字段名和尾随内容。所有字段均必填。

`service.example.json` 中的端口已对齐 R54 Lares Account 安全配置模板（见包内 `roomdemo/account/configs.tmpl/` 与 `roomdemo/account/README.md`）：Lares Account 健康端口 `8000`、HTTP `8100`、gRPC `9100`，Janus TCP `7001`，颜色为 `local`。部署或联调时请将 `account_url` 改为目标环境的实际地址；既有客户端继续支持在配置文件中自选其他合法地址与端口（如仍运行在 `8001` 的旧部署）。非回环账号服务需使用带可信证书的 HTTPS 入口。

包内 `roomdemo/account/configs.tmpl/{config.yaml,registry.yaml,secret.yaml}` 仅包含受 Git 跟踪的安全示例占位模板，不包含任何真实密钥或本地连接信息；开发者须自行提供 PostgreSQL、Redis、etcd 地址及 AES 密钥凭据。Account 服务在默认 `verify` 模式下经 `Scan → serve` 校验健康端口、可注册业务地址（`8100`/`9100`）与全部必填配置，缺项即拒绝启动；`PANTHEON_SCHEMA_MODE=init` 一次性建表流程保持不变。

关于 `deploy/` 为 Room 与 Player 拆分双不可变 Secret（`Secret/{name}` 仅含唯一 `config.json` 直接只读挂载 `/conf`、`Secret/{name}-uuids` 仅含 `user_uuid`/`spaces_uuid` 通过 `secretKeyRef` 注入；自 R67 起 Room 保留 `/conf` 只读配置挂载、可写 `/run/pantheon` 控制卷与精确参数 `-conf /conf`，不再携带游戏数据表，Player 与 `settle` 保持游戏表依赖），可运行包内 `python3 -B roomdemo/registry/config_check.py` 执行离线部署配置自检（末行输出 `CONFIG_OK`）；如需离线生成与校验默认四服务或显式 `sim/smoke` 六服务（含 Notice/Broadcaster、R49–R53 跨侧配置契约、R66 `settle purchase` 购买方配对与 R67 Room 无表参数约束）脱敏预览，可运行 `python3 -B roomdemo/registry/config_bundle.py`（末行输出 `BUNDLE_OK`，支持 `--mode default` / `--mode extended`）。

| 字段 | 类型 | 约束 |
| --- | --- | --- |
| `account_url` | string | HTTPS 地址可使用主机名或 IP。HTTP 仅允许字面回环 IP（如 `127.0.0.1`、`[::1]`，不接受 `localhost`）。禁止用户信息、路径、查询和片段。客户端拒绝 HTTP 重定向和代理 |
| `gate_tcp` | string | `host:port` 形式，端口为 `1`–`65535` |
| `client_key` | string | Ed25519 客户端私钥 PEM 路径，支持相对配置文件目录或绝对路径 |
| `server_cert` | string | X.509 服务端证书 PEM 路径，支持相对配置文件目录或绝对路径 |
| `color` | string | 非空且不含空白或控制字符 |
| `server_id` | int64 | 正整数，范围 `1`–`9223372036854775807` |
| `room_id` | int64 | 正整数，范围 `1`–`9223372036854775807`，全程作为唯一 `route_id` |
| `room_type` | int64 | 正整数，范围 `1`–`9223372036854775807` |

在目标 Lares 环境中提前准备两个不同 UID 的已有账号。不要把账号或密码写入配置文件、文档或版本库。凭据通过以下环境变量传入。

- `PANTHEON_OWNER_USER`
- `PANTHEON_OWNER_PASSWORD`
- `PANTHEON_GUEST_USER`
- `PANTHEON_GUEST_PASSWORD`

交互输入示例见 [README](README.md)。配置与凭据就绪后执行下列命令。

```sh
python3 roomdemo/run.py --service /path/to/service.json
```

## 只查询原房间

`python3 roomdemo/run.py --inspect /path/to/service.json` 必须单独使用。复用原配置和两组凭据，不换号、不交换账号。两次登录取得不同的 UID，登录可能更新会话。只有房主与 Janus 握手，按原房号发送一次 `RoomDetail`，请求中的 `room_id` 与 `route_id` 一致。此流程不发房间写命令。服务端仍可按正常读取逻辑激活房间、维护租约或目录。

只在房号、类型和房主视图一致时判断指定访客的状态。邀请和申请可以同时存在。没有申请或成员记录不能说明过去的请求从未执行。未找到、当前不可见和结果冲突均以非零状态退出，不能据此复用原房号。查询不会重发写请求，也不会执行补偿或清理。

## `--service` 执行顺序与真实写入影响

所有房间请求使用同一个正整数房号作为 `route_id`。

1. 客户端预检本地配置、PEM 密钥证书及两个账号不同。
2. 房主和访客分别登录 Lares 获取有效票据，核验两个 UID 不同，再分别建立 Janus 加密 TCP 会话。
3. 房主按该 `route_id` 请求 `RoomDetail`。查到开放房间时，即使房主、类型相同也会退出。只有收到 `ErrRoomNotFound` 且 `Room` 为空才继续。这个结果也可能表示房间已关闭。
4. 房主调用一次 `CreateRoom`。若该房号已关闭，服务端保留关闭记录并拒绝创建，客户端随即退出，不发送申请或审批。创建成功时核验房主、唯一成员、空申请列表、`room_type` 和 `room_id`。
5. 访客调用 `RequestToJoinRoom` 申请加入。房主调用 `RoomDetail`，核验唯一待审申请且房间基础信息未变化。
6. 房主调用 `ApproveRequestToJoinRoom` 批准。双方重读 `RoomDetail`，核验完整成员和房间信息完全一致。

> 该流程会在 Roma 的 MongoDB `spaces` 集合写入真实房间记录，并在 Redis 房间目录中登记该 `room_id`。流程结束后不会自动关闭或清理房间。

所选 `room_id` 必须由开发者独占且历史未使用。已关闭的房号仍会保留永久墓碑。建房前的 `RoomDetail` 核对无法原子排除同一身份并发创建同一 `room_id` 的竞争，仍须在分配侧保证房号独占。

## 失败与恢复处置

流程失败即停，错误只说明失败阶段和是否可能已写入，不回显秘密或底层原始错误。业务请求绝不自动重发，也不执行补偿删除。

- **写前失败**　配置、环境变量、PEM、登录、握手或建房前 `RoomDetail` 未通过时，未发起房间写入。修正问题或更换未使用 `room_id` 后可重新运行。
- **写后失败或未决写入**　在 `CreateRoom`、`RequestToJoinRoom` 或 `ApproveRequestToJoinRoom` 期间超时、断连、丢回复，或后续重读失败、结果不一致时，服务端可能已经写入。**禁止直接用原 `room_id` 重跑**。先用 `--inspect` 查询原房间，必要时再核对开发库 `spaces` 集合记录，确认实际状态后再人工处置。需要重新验证完整流程时，必须换用新的独占未使用 `room_id`。

### 自定义网关部署

解包后在空目录运行下面两条命令。第一条应显示 `gate-east-7`、`192.0.2.8:18000` 和两个地址。第二条因地址重复退出。可修改 `roomdemo/gateway.example.json` 中的节点名或端口后重试。

```sh
./roomdemo/janus-registration roomdemo/gateway.example.json 192.0.2.8 42 etcd-a:2379 etcd-b:2379
./roomdemo/janus-registration roomdemo/gateway.example.json 192.0.2.8 42 etcd-a:2379 etcd-a:2379
```

检查器使用与服务相同的配置校验逻辑。解析器识别完整 Bootstrap 字段，请只传不含凭证的 label 和 server 节选，不要传完整配置。参数依次为只含 label、server 的 Bootstrap JSON、Pod IP、预期集群 ID 和 1–16 个互不重复的 etcd 地址（小写 DNS 名或单播 IP 加端口）。只检查注册配置格式和一致性，不会调用凭证服务或连接网络。示例地址和 42 仅供演示。

部署时在现有 Janus 配置中设置 label、server 和 `etcd.endpoints`，设置 `PANTHEON_POD_IP` 和 `PANTHEON_GATE_CLUSTER_ID`（可信运维记录的十进制正整数）。六端口必须各不相同，WS 路径为 /ws。只有 IPv4 Pod 的健康监听可绑定 0.0.0.0，实际发布 Pod IP。节点名在整个集群中唯一，原槽和待清理记录继续生效。正常退出后仍由控制器处理待清理记录，请先确认控制器支持目标节点。

只适用于端点稳定的受信网络。注册前每个地址都须能查询 Status，且均属于预期集群，任一无法确认即拒绝注册。运行时不允许将地址指向其他集群。离线检查不验证实际监听、集群可达性、外部客户端适配或生产可用性。

### 多地址 etcd 注册配置

仅面向同一受信、地址全寿命稳定的 etcd 集群扩展多地址注册，不扩副本、不切流，也不自动创建 etcd 集群。

- **五服务配置与兼容规则**：Lares Account / Notice 与 Roma Player / Room / Broadcaster 沿用各自现有 YAML `etcd.endpoints` 数组，采用与 Janus 相同的地址语法限制（1–16 个互不重复的小写 DNS 名或单播 IP 加端口 `host:port`）。单地址且未设置 `PANTHEON_ETCD_CLUSTER_ID` 时保留旧单地址兼容；多地址部署必须显式设置共用环境变量 `PANTHEON_ETCD_CLUSTER_ID`（无前导零的正十进制 `uint64`，显式空值同样拒绝；与 Janus 的 `PANTHEON_GATE_CLUSTER_ID` 取同一集群号）。显式设置该集群 ID 时（包括单地址配置）均按与 Janus 相同的 `host:port` 规则校验端点。
- **启动预检与运行期切换**：服务在首次 `Grant` 与注册前对全部端点执行有界 `Status` 核验并确认均属于同一预期集群 ID（Roma 覆盖 `ownership.StartForSlot` 中的 boot 与注册两套租约）；混群、超时或任一端点不可确认均零写入并拒绝启动。运行期持续核验 `Grant`、`Txn`、续约与退出响应并防止端点漂移；同集群丢失单点时，由原生客户端沿剩余固定端点切换并保持原租约续存，不盲目重放，失权即拒绝。
- **共用控制器拓扑前提**：`deploy/` 共用控制器保留原单 etcd 兼容，同时支持显式多地址拓扑，将固定端点组、集群号、进程配置与持久状态绑定一致；写前预检全部端点，所有 `etcdctl` 读写、清理与恢复均共用该固定端点组（不依赖单一失联节点如 `etcd-0` 执行命令）。恢复时拓扑不符立即拒绝；失联、歧义或清理丢回执均不重放，转入只读核对。继续保持原 `DEV`/`local` 与默认 `sim`/`bench` 拓扑，不创建集群。
- **独立包与回退前提**：独立包保留上方 `janus-registration` 示例，并新增无参入口 `./roomdemo/roma-registry`（输出 `ROMA_REGISTRY_OK`）与 `./roomdemo/lares-registry`（输出 `LARES_REGISTRY_OK`），以及扩展后的 `python3 -B roomdemo/registry/registry_demo.py`（末行 `REGISTRY_OK` 前输出 `MULTI_ENDPOINTS_OK`）。从多地址配置回退至旧单地址前，须先排空在途请求、完成业务对账并确认旧租约与 `pending` 清理记录全部结清，切勿直接切换端点或混用各版程序。

### 结算订单自动兑现配置

R51 在既有订单结算域与 Player 服务间建立基于不可变持久化证明的自动兑现通道。仅覆盖已核验新成交订单的背包自动兑现流程，不接入真实支付商店或真人支付，不涉及退款，也不构成生产支付验收结论。

- **既有 `settle init` 与 `settlement_scope` 绑定**：部署前须先通过既有 `app/player/cmd/settle` 以建表账号离线执行 `init`（`settlement.Init`），在隔离 PostgreSQL 库中补齐独立待发队列表并绑定 `settlement_scope`（沿用 `(label.profile, label.color, data.mongo.database)` 原编码规则）。启用自动兑现后，Player 在启动阶段经正式 Wire 接入并调用 `settlement.OpenDelivery` 校验表结构、运行账号读写权限与同一 `settlement_scope`，任一项不匹配即拒绝启动。
- **同期开关与旧订单隔离**：通过环境变量 `PANTHEON_PAYMENT_DELIVERY` 控制：未设置或为 `0` 时关闭（默认），设为 `1` 时开启，其他取值拒绝启动。`settle` 与 `Player` 须按变更窗口同步启用。仅在 `PANTHEON_PAYMENT_DELIVERY=1` 时，`settle` 在 `payment_intents → orders + settlement_outbox` 成交同事务另行写入独立待发队列并原样冻结 `store`/`trans_id`/`uid`/`product`/`cents` 与完整 `Prize`（即使已核验新成交的 `Prize` 含零值或异常数量也冻结原值，不通过改表自动换奖；随包 `RechargeProduct.json` 三档均为道具 1 正数奖励），仅合法正数库存道具实际可兑现。默认不启用，历史旧订单不回填；既有 PvP 结算、`settlement_outbox.delivered` 投影回执及旧订单管理接口保持不变。
- **登录后延迟可见、周期顺序、每秒轻量探测与阻塞重试**：Player 仅在既有 `life.Worker` 单键串行内按真实玩家对象的 UID 限时拉取本用户待发新单，绝不由外部指定发货。登录流程先独立生成登录回包再静默兑现，用户看到的登录返回为本轮兑现之前的状态；在线周期兑现严格置于全部库存恢复与通知之后，防止同轮其他回调泄露未保存余额。自 R72 起，在线周期仍保持**每秒查询一次**：当 `DeliveryReceipt` 在当前激活内经 PostgreSQL 精确确认后，Player 在内存中保留完整深拷贝确认回执，后续空闲 tick 经可选接口 `settlement.PendingProbe`（`HasPending`）每秒轻量探测一次（无新单时零 `Get`/`NextPending`/`Ack`），发现新单时同轮先重新 `Get` 对账防冲突再调用 `NextPending`（详见 [在线自动发货冗余查询治理（R72）](#在线自动发货冗余查询治理r72)）。兑现仅对合法正数库存道具（正数已配置道具 ID、正数且不超过 `MaxInt64`）先整单预检再一次变更，若冻结 `Prize` 含零值、非法道具或异常数量，或任一项满仓溢出，待发整单均不进背包、原样保留待发（不拆单、不截断，也不通过改表自动换奖），按 UID 稳定顺序单单推进：满仓溢出待容量恢复后整单自动重试入账；含零值或异常数量的待发单会阻塞同玩家后续订单，须停写排空并人工对账处理。静默入包后仅设置待持久化标记并触发 `ChangedImmediately`，交由既有 Worker 随事件异步 checkpoint，本轮不推送、不 ack，也不新增发奖通知或同步 checkpoint；持久化确认后的新库存通过现有正式查询或下次重新登录查看，不更改登录或传输协议。
- **不可变持久化证明与恢复规则**：待发内容随背包同 token/version CAS 快照落盘成功（或换主重载见到同一证明）后才产生不可变持久化证明（包含 `scope`、订单键、完整冻结内容、保存版本与保存时 token），普通保存不改写历史证明；每名玩家同一时刻仅推进一单，未确认上个已持久化证明完成独立幂等 ack 前不得覆盖。`Save` 结果未知时停止写入并重载核对；PG `Ack` 结果未知时，下一步由 Worker 复验写权有效后再重读 PostgreSQL 核对；换主后新主可凭同一历史证明完成未确认单的幂等 ack，失权后禁止发起新请求，换主前已发出的迟到提交仅能凭完全匹配条件确认旧主自己已持久化的原单，无法覆盖或确认新单。历史无标记旧存档向下兼容，损坏标记拒绝加载。
- **停写迁移、离线核对与回退**：切换或回退至关闭态/旧版服务端（R72 回退基线 `6456799`，整体退回自动兑现前基线 `678b51f`）前，必须先停写并排空在途玩家会话与结算任务，完成 PostgreSQL 待发队列与玩家存档持久化标记对账，**保留待发队列数据与玩家存档中的历史标记**，禁止清理未核账数据或新旧版本混用写者。独立发行包提供无参离线入口 `./roomdemo/roma-player --delivery`（仅此 flag，末尾依次输出唯一相邻两行 `DELIVERY_DIAG_OK` 与 `DELIVERY_OK`），仅模拟外部持久化与已核验支付源，不连接真实数据库或支付商店，不宣称已有真人支付。

### 全服公开广播直连网关下行配置

R52 初始扩展全服公开 `Broadcast` 下行通道，R75 统一扩展至 TCP、WS 与 KCP 三传输协议（共用同一 `Service`），R76 在保留静态网关清单的同时新增每批一致快照动态网关发现模式（`PANTHEON_BROADCAST_DISCOVERY=1`，与静态 `PANTHEON_BROADCAST_GATES` 互斥）。两项均未启用时沿用原 Redis `gate.broadcast.message` 发布，单推 `Push`、多播 `Multicast` 与玩家绑定流不变。

- **双端开关与受信隔离网**：
  - Broadcaster 支持两种互斥直连模式（显式空白、非法取值或两项并存均在依赖初始化前拒绝启动；均未设置时沿用 Redis）：
    - 静态清单模式：`PANTHEON_BROADCAST_GATES`（逗号分隔的 1–16 个互不重复的受信静态 `IPv4:port`），按配置顺序逐网关单次有界直连 Janus gRPC `PushService.Push`（禁用 gRPC 自动重试与代理，无业务重试，不回落 Redis）。
    - 动态发现模式（R76）：`PANTHEON_BROADCAST_DISCOVERY=1`（默认关闭），每批复用既有 etcd 客户端对 `/microservices/janus.gate.interface/` 做有界全量一致快照读取（默认 `1s`）并按 `boot` 升序稳定排序（上限 16），并发单推（单网关默认 `3s` 超时、禁用代理、无重试）并在批次结束后关闭全部连接（Broadcaster 服务端默认 `5s`，官方 `Publisher` 客户端 `Broadcast` 默认 `6s`、`Push`/`Multicast` 维持 `2s`，均继承调用方更短期限与取消）；发现异常、空匹配集、冲突、损坏记录或超上限均返回 gRPC `Unavailable` 且不附结果 trailer（客户端对应 `downlink.ErrUnavailable`），绝不回落 Redis。动态模式不承诺在发现层按 `SID` 过滤，仅使用本进程 `profile`、`color` 与合法正公告 `SID`；多服模式（`PANTHEON_MULTI_SID=1`）下同时强制路由头 `pantheon-broadcaster-sid` 与公告 `SID` 均等于本进程 `SID`（旧静态模式跨服指定目标 `SID` 语义保持不变）。
    - 任一直连模式启用期间，Broadcaster HTTP `POST /broadcast` 明确返回 501 拒绝，避免丢失按网关尾部回执；原准入与排空语义保持不变。
  - Janus 通过环境变量 `PANTHEON_GATE_BROADCAST_CALLERS` 配置允许调用 gRPC `PushService.Push` 的精确直连 IPv4 白名单（逗号分隔、无空白、互不重复）；默认禁用，显式空白或格式错误拒绝启动。校验仅采信实际网络对端 IPv4，不信任任何代理转发头；Janus HTTP Push 永久禁用。两端均运行于受信隔离内网，由上游完成业务鉴权；动态发现模式下，同色不同服网关可能收到推送 RPC（无匹配会话时返回 `empty`，绝不向不同 `SID` 会话投递），因此要求同色网关处于同一受信域并共享一致的调用方 IPv4 白名单。
- **冻结公开公告 Packet 与匹配语义（R52 首次冻结，R58 正式登记；既有线格式与 gitlink 冻结）**：
  - R52 最初冻结该公开公告单帧契约，R58 已在顶层 `api/api-client`（`d96efe8`）与随包 `roomdemo/contract/`（`packet/packet.proto`、`module/modules.proto`、`sequence/announcement.proto`、`docs/client-frames.{json,md}`）正式登记 `ModuleID.Announcement=7` 与 `AnnouncementSeq.PublicNotice=1`；既有 `Packet` 线格式、模块 `1..6` 及三仓全部 16 个子模块 gitlink 保持冻结不变。
  - 两侧严格校验单条公开公告专用 `Packet`：`mod=7`（不占用客户端既有 `1..6` 或握手）、`seq=1`、`obj=0`、`data_version=0`、`data` 为 `1..1024` 字节合法 UTF-8 纯文本且不含控制字符，其他均拒绝（含私信、多条 `bodies`、非法模块/操作号或控制字符）。
  - `PushRequest.body` 直接投影，gRPC metadata 必须携带单值 `x-pantheon-color`（匹配 `[a-z][a-z0-9-]{0,31}`）与 `x-pantheon-sid`（规范正 `int64`）。当前 Lares 签发本服正 `ServerId`，公开广播 `SID` 用于范围匹配，旧零票仅在 `PANTHEON_SID` 默认未显式配置且 `CS` 为 `0` 或 `1` 时按兼容条件映射至 `1`。
  - Janus 自 R75 起统一挂接 TCP、WS 与 KCP 会话（共用同一 `Service`；R52–R74 历史版本仅挂接 TCP），经统一正式 `afterBroadcastConnect`/`afterBroadcastDisconnect` 先完成 `RegisterPublication` 再登记 `RegisterBroadcastWorker`（失败不得残留，断连按 Worker 引用精确注销，保留原授权、WS Origin 校验与换代 guard），核验 `svc.routes.CheckSession` 并通过既有 `PushGuarded`（在 `BeforeWrite` 再次确认仍为当前活动会话）经 R71 有界工作池限时入队到原单写队列，不在 `Routes.mu` 或 `Gate.mu` 持锁阻塞；换代后绝不写入旧连接，不撤回已入队在途消息，排空期间、限时超时或队列满均不得伪报成功。
- **尾部回执、状态分类与客户端契约**：
  - Janus 正常执行完成返回 gRPC `OK`，通过单值规范非负整数 trailer `x-pantheon-queued` 与 `x-pantheon-failed` 报告计数：`q>0, f=0, pushed=true` 对应 `queued`；`q=0, f=0, pushed=false` 对应 `empty`；`q>0, f>0, pushed=false` 对应 `partial`；`q=0, f>0, pushed=false` 对应 `failed`。入队前明确拒绝返回 `PermissionDenied` 或 `InvalidArgument` 并附单值 trailer `x-pantheon-rejected=1`；其余错误、状态/计数矛盾或缺失回执一律判为 `unknown`。
  - Broadcaster 通过 gRPC trailer 返回 `x-pantheon-gates=<N>` 与逗号分隔的 `x-pantheon-results`（每项取 `queued`、`empty`、`partial`、`failed`、`rejected`、`unknown` 之一）：静态模式（`PANTHEON_BROADCAST_GATES`）下结果按固定配置顺序排列，可据此定位具体受影响网关；动态发现模式（`PANTHEON_BROADCAST_DISCOVERY=1`）下结果仅按该批快照的 `boot` 升序排列，不含网关身份或快照版本，仅凭回执或事后重读注册中心均不能定位具体失败网关（快照失败、空集、损坏、冲突或超上限时返回 gRPC `Unavailable` 且不附结果 trailer）。仅全部为 `queued` 或 `empty` 时返回 `OK`，其余情况均返回非 `OK`。正式调用方应使用 `Publisher.BroadcastWithReport` 解析并校验完整回执；显式配置较短超时或调用方传入更短期限/提前取消可能先于下游完成而失去回执，缺失、无结果 trailer 或矛盾均返回不可确认（`downlink.ErrUnavailable`），严禁自动重发，不承诺玩家端实收，也不提供补发。
- **离线验证与回退顺序**：
  - 独立发行包提供两个互不替代的纯回环验证入口：
    - 静态双网关多传输与慢端防护：`./roomdemo/janus-room --downlink`（联动同目录 `roma-broadcast --downlink`、`--downlink-partial` 与 `--downlink-slow`，依次输出三个唯一独立 LF 标记 `DOWNLINK_SLOW_OK` → `DOWNLINK_TRANSPORT_OK` → 末行 `DOWNLINK_OK`），用于核对双网关 TCP/WS/KCP 多传输匹配实收、WS 真断连/重连、错色与错服（同 Zone 不同 SID）对照隔离、部分失败不重发及 `gw2` 16 个满队慢端防护。
    - 动态网关发现（R76）：`./roomdemo/janus-room --downlink-discovery`（单次联动同目录 `roma-broadcast --downlink-discovery <A> <B> <D>`，7 批演练动态增删、换代、空集、过时不可达与发现异常，清理后仅输出 `DOWNLINK_DISCOVERY_OK\n`）。
    - 上述入口均与旧入口 `python3 roomdemo/run.py --broadcast`（默认 Redis 发布路径）独立；不连接真实外部网络或生产 etcd，不替代源仓确定性测试或生产网络/发现验收。
  - **回退顺序**：回退默认 Redis 发布时，必须**先停 Broadcaster 直发（移除 `PANTHEON_BROADCAST_DISCOVERY` / `PANTHEON_BROADCAST_GATES` 并确认切回 Redis 发布），再停 Janus 接收（移除 `PANTHEON_GATE_BROADCAST_CALLERS`）**；R76 回退至 R75 切回 Janus `645a95c` 与 Roma `93e8cfa`，更早版本回退基线见 [网关直连广播慢端防护与上游下游恢复（R71）](#网关直连广播慢端防护与上游下游恢复r71)、[网关直连广播多传输接入（TCP/WS/KCP）与三标记核对（R75）](#网关直连广播多传输接入tcpwskcp与三标记核对r75) 与 [全服公开广播动态网关发现（R76）](#全服公开广播动态网关发现r76)。

### 公会独立域与 Room 同宿部署配置

R53 在 Room 服务内新增独立公会域（`app/room/internal/guild`），沿用既有 Room gRPC Tunnel、真实会话、`base.Link`、boot 选择/重定向、guard、容量与联合准入排空机制，与房间（`spaces`）保持同号完全隔离。不修改 `deploy/` 共用控制器；R53 最初冻结该单帧契约，R58 已在顶层 `api/api-client`（`d96efe8`）与随包 `roomdemo/contract/`（`packet/packet.proto`、`module/modules.proto`、`sequence/guild.proto`、`docs/client-frames.{json,md}`）正式登记 `ModuleID.Guild=8` 与 `GuildSeq`（`GuildCreate=101`、`GuildApply=102`、`GuildApprove=103`、`GuildDetail=104`），同时既有 `Packet` 线格式、模块 `1..6` 与三仓全部 16 个子模块 gitlink 保持冻结不变。

- **双端开关与作用域边界**：
  - 仅限同一 `profile`/`color` 与全局唯一 `UID`；`SID` 为经认证会话选择的正数服号（非权限凭据），跨服指同色不同 `SID` 玩家间的建会、申请、审批与查看。
  - 通过环境变量 `PANTHEON_GUILD` 控制：未设置或为 `0` 时关闭（默认），仅设为 `1` 时启用，其他取值或显式空白均拒绝启动。Janus 与 Roma 须协同配置开关；关闭期间 Janus 在解压前直接拒绝 `mod=8` 请求，绝不回落 Player。
- **独立专用连接、账号隔离与启动校验**：
  - **主账号保持不变**：原有 `schema.Verify` 仅允许 Player/Room 主账号 `admin.pantheon` 持有 `pantheon` 库（`user`/`spaces`）的固定精确最小权限，不能复用该账号访问公会库。原有 Player/Room 账号、`schema.Verify`、`pantheon` 库配置及 `deploy/` 部署控制器全部保持不变；Roma `app/room/internal/guild` 的 `NewProduction` 保留原签名以核验原 `db.Name()` 仍为 `pantheon`，且绝不使用原客户端访问 `pantheon_guild`。
  - **按开关懒加载、Room 配置缓存隔离与专用参数**：Room 正式入口在载入 Kratos 通用配置源去前缀前仅精确过滤 `PANTHEON_GUILD_MONGO_SOURCE` 与 `PANTHEON_GUILD_UUID` 两个原键（不修改进程环境，仅针对 Room 通用配置缓存与占位符展开，不宣称未枚举 `os.Environ`），无论 `PANTHEON_GUILD` 未设置、`0` 还是 `1`，这两个键均不进入 Room 通用配置缓存。当 `PANTHEON_GUILD` 未设置或为 `0` 时，不解析这两项、不进入通用配置缓存、不建立公会库连接。当 `PANTHEON_GUILD=1` 时，仅由 `guild.NewProduction` 专门读取校验按 `profile`/`color` 隔离的独立专用连接源 `PANTHEON_GUILD_MONGO_SOURCE` 与 32 位小写十六进制集合 UUID `PANTHEON_GUILD_UUID`：
    - `PANTHEON_GUILD_MONGO_SOURCE` 沿用 Roma 既有无协议前缀格式，**禁止**携带 `mongodb://`、`mongodb+srv://` 等协议前缀，禁止重复或歧义查询参数，禁止 `directConnection`。
    - 认证用户必须为独立专用账号 `admin.pantheon_guild`（`authSource=admin`，非空密码），数据库路径严格为 `/pantheon_guild`，查询参数严格限定 `replicaSet=rs0`、`readPreference=primary`、`readConcernLevel=majority`、`w=majority`、`retryWrites=false`；专用客户端内部同时强制 `retryReads=false`。
    - 服务端日志与错误返回严格禁止输出原始 URI、凭据或底层驱动原始错误文本。
  - **单连接闭环核验与生命周期**：`NewProduction` 使用 `PANTHEON_GUILD_MONGO_SOURCE` 建立独立专用连接，并在**同一个真实连接**上按顺序完成全部核验与业务访问：
    1. 执行 `admin.runCommand({ connectionStatus: 1, showPrivileges: true })`，核验唯一认证用户为 `admin.pantheon_guild`，且有效权限**精确等于**以下五项（严格拒绝多授、少授、越库、集群权限或 `createCollection`/`createIndex`/`drop`/`remove` 等 DDL/删除权限）：
       - 资源 `{ db: "pantheon_guild", collection: "" }`：`["listCollections"]`
       - 资源 `{ db: "pantheon_guild", collection: "guilds" }`：`["find", "insert", "update", "listIndexes"]`
    2. 只读核验 `pantheon_guild` 库中仅存在手工预置的普通集合 `guilds`（无额外集合选项）、集合 UUID 与 `PANTHEON_GUILD_UUID` 一致，且仅存在默认 `_id_` 升序索引；运行期严禁执行任何 DDL。
    3. 核验通过后，由同一专用客户端承担后续公会业务读写。任一启动核验失败时即时断开该专用连接并拒绝启动；正常停机时持有该连接至联合 `Drain` 完成后再有界断开。
- **可独立复现的手工初始化、专属授权与配置步骤**：
  1. 使用具备管理权限的运维账号在目标副本集（`rs0`）的 `mongosh` 中手工预建 `pantheon_guild.guilds` 并读取 32 位小写十六进制 UUID（不改动 `pantheon` 库及 `admin.pantheon`）：

```js
use pantheon_guild
db.createCollection("guilds")
// 核对仅存在 guilds 单集合且仅含默认 _id_ 索引
db.getCollectionInfos()
db.guilds.getIndexes()
// 读取 32 位小写十六进制 UUID，作为 PANTHEON_GUILD_UUID
db.getCollectionInfos({ name: "guilds" })[0].info.uuid.toString("hex")
```

  2. 在 `admin` 库创建精确五项权限的专用角色与独立账号 `admin.pantheon_guild`（交互输入密码，切勿将明文密码写入文档、版本库或日志）：

```js
use admin
db.createRole({
  role: "pantheon_guild_runtime",
  privileges: [
    { resource: { db: "pantheon_guild", collection: "" }, actions: ["listCollections"] },
    { resource: { db: "pantheon_guild", collection: "guilds" }, actions: ["find", "insert", "update", "listIndexes"] }
  ],
  roles: []
})
db.createUser({
  user: "pantheon_guild",
  pwd: passwordPrompt(),
  roles: [{ role: "pantheon_guild_runtime", db: "admin" }]
})
```

  3. （可选只读自检）以 `admin.pantheon_guild` 登录目标副本集执行 `db.getSiblingDB("admin").runCommand({ connectionStatus: 1, showPrivileges: true })`，核对 `authenticatedUsers` 仅含 `admin.pantheon_guild` 且 `authenticatedUserPrivileges` 仅包含上述两项资源共五项权限。
  4. 启动 Roma Room 时在私有进程环境中配置以下环境变量（URI 严禁加 `mongodb://` 前缀；参数仅保留下述 6 项，客户端内部自动强制 `retryReads=false`）：

```sh
export PANTHEON_GUILD=1
export PANTHEON_GUILD_UUID="<32位小写十六进制UUID>"
export PANTHEON_GUILD_MONGO_SOURCE="pantheon_guild:<password>@<host>:27017/pantheon_guild?authSource=admin&replicaSet=rs0&readPreference=primary&readConcernLevel=majority&w=majority&retryWrites=false"
```
- **冻结协议与紧凑二进制单帧字段表**：
  - 独立 Packet `mod=8`（不占用客户端既有 `1..6` 或 R52 公告下行 `mod=7`）；固定正数 `route_id` 为公会 ID（`int64 > 0`）；`Obj` 仅由 Janus 归一化（沿用 Room 外部 `Obj`/`RouteId` 约定）；`data_version=0`；禁止分片与压缩（Janus 在解压前显式拒绝压缩或分片）；`isPush` 恒为 `false`（无下行推送通知）；沿用 `TunnelResponse` 的 `index`/`obj`/`envelope`，客户端原样收到 `mod`/`seq`/`index`。
  - 操作人 `UID` 与正数 `SID` 严格取自 Janus 已认证会话，客户端不得传递操作人身份字段。

| 方向 / 操作 | `seq` | 载荷结构（大端字节序） | 说明 |
| --- | --- | --- | --- |
| 请求：创建公会 | `101` | 严格 1 字节：`[0x01]` | 格式版本 `1`；版本 `0` 仅作不可见保留，首帧 `Save` 提交决定会长 |
| 请求：申请入会 | `102` | 严格 1 字节：`[0x01]` | 格式版本 `1`；每会最多 32 条待审申请 |
| 请求：批准申请 | `103` | 严格 9 字节：`[0x01]` + `target_uid`（8B 正 `int64`） | 仅会长可调用；支持申请人离线审批；先提交取得第 2 个成员席位 |
| 请求：公会详情 | `104` | 严格 1 字节：`[0x01]` | 格式版本 `1`；返回按角色裁剪的当前视图 |
| 响应：失败（非零 `code`） | 同请求 | 严格 2 字节：`[0x01, code]` | `1` 禁止、`2` 冲突、`3` 已满、`4` 不存在、`5` 不可用、`6` 无效 |
| 响应：成功（`code=0`） | 同请求 | `[0x01, 0x00]` + `snapshot_version`（8B 正 `int64`）+ `self_role`（1B）+ `member_count`（1B）+ 成员列表（每项 16B：`uid` 8B + `sid` 8B）+ `applicant_count`（1B）+ 申请列表（每项 16B：`uid` 8B + `sid` 8B） | `self_role`：`0` 访客、`1` 会长、`2` 成员、`3` 申请中；会长固定排在成员列表首位 |

- **业务规则、可见性与故障处理**：
  - 玩家可加入多个公会；单个公会内 `UID` 唯一，上限 2 名成员（含会长）与 32 条待审申请；暂不提供离开、解散、改职或推送通知。同会长重复创建、已入会成员或重复待审申请、重复批准已入会成员均返回 `code=0` 与现状且不写库（`snapshot_version` 不变）；其他玩家重复创建同一公会返回 `code=2`（冲突）；非会长审批返回 `code=1`（禁止）；满 2 人后保留既有待审申请但不可批准，新申请与超额审批均返回 `code=3`（已满）。
  - 可见性裁剪：未批准申请仅会长可见；普通成员仅见成员列表（`applicant_count=0`）；访客与申请人仅见自身 `self_role`（`member_count=0`、`applicant_count=0`）。
  - 非创建请求（`102`–`104`）访问不存在或未提交 `v0` 记录时返回 `ownership.ErrMissing` → gRPC `NotFound "guild missing"` → Janus 本地回复 `code=4`（绝不将未知系统错误伪装为不存在）。写入结果未知时立即停止写入并清理内存缓存，转入只读核对，禁止盲目重放。
- **专库独立健康与降级恢复（R56）**：
  - 启用 `PANTHEON_GUILD=1` 且启动校验通过后，Roma `guild.Runtime` 启动单协程有界后台探活（周期 3s、单次超时 2s、新鲜度 10s），复用专用连接持续核验权限、集合 UUID 与 `_id_` 索引；Room 健康服务独立注册 `/guild-readyz`（健康返回 `200`，未完成首次在线校验、降级、过期、失权或停机返回 `503`；未启用公会时不注册该路径、不连不探）。
  - 普通运行期探活失败或过期不退役共享 `ownership.Node`，不影响 Room `/readyz` 与同连接普通房间请求。未执行的新 `Bind`（含创建）返回精确 gRPC `FailedPrecondition`（`"guild dependency unavailable"`），由 Janus 精确映射为公会 `code=5` 且不重试；已有有效绑定流在业务前与 actor 内复查并直接回 `code=5`，原有窗口、失权和 `ErrUnknown` 保护不变，恢复后仅允许仍持有效写权与有效令牌的请求；停机 `Drain` 取消并等待探活协程退出后再断开专用连接，错误日志不泄露凭据或 URI。
- **离线验证边界与回退顺序**：
  - 独立发行包保留纯回环编排入口 `python3 -B roomdemo/run.py --guild`（依次编排 `roma-room --guild` 与三段全新 `janus-room --guild setup|approve|restore`，核对 `GUILD_IDLE 3/4/4`、`GUILD_SAVED 4` 并以末行 `GUILD_OK` 退出 `0`），另新增 `python3 -B roomdemo/run.py --guild-health`（编排 `roma-room --guild-health` 与 `janus-room --guild-health`，同一连接创建房间与公会 72，经 `PROBE_DOWN`/`DEGRADED` 与 `PROBE_UP`/`RECOVERED` 验证降级时旧流详情与新绑定均回 `code=5`、同连接房间继续正常、恢复后原公会详情成功，分别以 `GUILD_GATE_OK`、`GUILD_ROOM_OK` 与末行 `GUILD_HEALTH_OK` 退出 `0`），另可运行 `./roomdemo/janus-room --help` 确认退出码 `0`。上述入口仅替身化外部存储与探针，**不构成真实 MongoDB 副本集、多实例接管或生产环境验收**。
  - **回退顺序**：停用或回退公会功能时，必须**先关闭 Janus 侧 `PANTHEON_GUILD` 路由并排空核对在途请求，再关闭 Roma 侧 `PANTHEON_GUILD`**，全程**保留 `pantheon_guild` 数据库与 `guilds` 集合数据**（严禁删库删表）。确需回退服务端代码时分别切换至 Janus `9e7a136` 与 Roma `8b9a9ca`；仅本地演示包异常时另建空目录整体回退至 R52 独立包，勿混用各版程序。

### 正式启动配置错误分类与日志保护（R57）

七个正式服务入口（Roma `player`/`room`/`settle`/`broadcaster`、Janus `gate`、Lares `account`/`notice`）在启动配置加载与校验失败时统一非零退出，并仅在 `stderr` 输出固定单行 `stage=<stage>` 诊断（`config_load`、`config_scan`、`config_required`、`config_close`、`dependency_init`、`startup_panic` 等），不回显配置原值、DSN、路径或原始底层错误；正常运行期业务日志、既有的排空控制命令、`env → file` 优先级、Room 公会环境变量过滤与 Settle 业务错误分类均保持不变。

- **建连前拦截与一次性快照**：配置加载封装 Kratos `Source.Load` 且不启动真实异步 Watch，在静默默认 `slog` 与标准库 `log` 中完成 `Load → Scan → Close` 后恢复日志；Player 与 Room 在 `schema.Verify` 之前完成必填配置校验，Gate 在控制监听之前完成校验，Settle 在 `pg.NewPool` 之前完成 `init` + 标准输入 `{}` 的坏配置拦截；`xlog.Init` 之后的依赖初始化与失败清理同样受启动日志保护，正常运行前恢复正式日志。
- **独立包离线校验入口**：随包 `roomdemo/startup/{player,room,settle,broadcaster,gate,account,notice}` 对应七个正式二进制，`python3 -B roomdemo/startup/check.py` 在临时干净环境且不连外网条件下依次验证坏 YAML（`config_load`）、`data` 类型错（`config_scan`）与缺段/空对象 `{}`（`config_required`，含 `settle -conf <tmp> init` 标准输入 `{}`），确认非零退出、精确 `stage=` 与零哨兵泄露，末行输出 `STARTUP_OK`。

### 公告、公会正式协议与 Mercury 客户端验证（R58）

顶层 `api/api-client` 权威契约随包复制到 `roomdemo/contract/`（保持目录结构，含 `packet/packet.proto`、`module/modules.proto`、`sequence/announcement.proto`、`sequence/guild.proto`、`docs/client-frames.{json,md}` 及覆盖全部契约文件的 `SHA256SUMS`），不改动既有 `Packet` 线格式、`1..6` 模块编号或各仓 `api/client` gitlink。

- **独立包离线校验入口**：`python3 -B roomdemo/run.py --mercury`（与全部其他模式互斥）读取 `roomdemo/contract/docs/client-frames.json` 原文送 `janus-room --client-frames` 标准输入，严格核验退出码 `0`、两行小写十六进制公告 `Packet` 与末行 `CLIENT_FRAMES_OK`，随后仅将前两行公告原样转发给 `roma-room --mercury` 标准输入；`roma-room --mercury` 除沿用进程内正式 `mercury/client` 直连 `guild.Runtime` 演练双 UID 四操作、连续公告按序交付、旧 `1..6` 推送保留、错误关联/畸形帧拒绝与 R65 失同步换连恢复外，自 R69 起额外经由真实回环 TCP `tcp.NewClient → fabrica-net Dialog → mercury/client → guild.Runtime`（由正式 `Worker.Exchange` 统一管理认证等待，无宿主认证轮询）执行多帧收发、空闲公告接收、干净停机与握手失败拒绝闭环，末行输出 `MERCURY_OK` 退出 `0`。原有 `--guild`、`--guild-health`、`--downlink` 与 `startup/check.py` 保持不变。

### 支付异常订单只读诊断与奖励静态预检（R59）

- **商品表奖品静态预检**：`gamedata.Load` 在重复 `RechargeProduct.ID` 校验后同步核验每条商品配置含非空 `Prize`、全部道具正 ID 且存在于 `ResourceItem`、数量非零且不超过 `min(MaxInt64, item.Max())`，从源头拦截新毒单；历史已冻结订单原值不变。
- **正式只读诊断命令（`roomdemo/startup/settle delivery-status`）**：输入 `{uid}` 或成对 `{uid, store, transaction}`，仅需独立只读 PostgreSQL 角色（`USAGE` schema 及 `settlement_scope`/`payment_deliveries` 的 `SELECT` 权限），绕过 `PANTHEON_PAYMENT_DELIVERY` 开关与 Mongo 连接，在单一只读一致快照内返回队首 `seq`/阻断态、指定单 `seq`/状态/冻结校验及证明有效性（`proof_version`/`proof_epoch`），坏队首不遮挡后单，缺/坏目录表时显式标 `catalog_checked=false` 且不否定有效已兑现证明，不输出原交易号或敏感凭据，不执行 `Ack`/跳单/修库，不推断背包容量。
- **离线验证与回退**：独立包中无 PG 演示 `./roomdemo/roma-player --delivery` 复用正式 `settlement.DiagnoseDeliverySnapshot` 核对正常幂等与只读诊断场景，依次输出 `DELIVERY_DIAG_OK` 与 `DELIVERY_OK`；真实数据库与纯 `SELECT` 角色权限隔离由源仓 `-tags=localpostgres` 私有临时 PostgreSQL 19 验证。源码回退至 Roma `83dd4b3`，独立包异常时另建空目录整体回退至 R58 独立包（`roomdemo-r58-darwin-arm64.tar.gz`），勿混用各版程序。

### Room 解除全量配置表依赖与双证自检（R60）

- **解除无用耦合与参数兼容**：Roma `app/room/cmd/server` 不再导入或调用 `gamedata.Load`，避免非 Room 业务表缺失或损坏阻断 Room 启动；保留 `-gamedata` 命令行参数及路径基本校验（不访问磁盘目录）以兼容既有脚本与容器参数，不新增启动开关或绕过路径，原有配置快照、`schema.Verify`、注册、权限过滤与健康保护不变；Player、`settle` 与 `gamedata` 校验保持不变。
- **独立包离线双证（`python3 -B roomdemo/startup/check.py`）**：纯 Python 标准库离线执行，在既有七服务坏配置分类外对正式 `room` 二进制追加双证——校验 `room` 不含 `roma/gamedata.Load`/`main.loadGameData`/`roma/gen/gamedata` 符号同时以 `player` 含 `roma/gamedata.Load` 作阳性对照（避免仅凭 `schema_verify` 误判或假绿），并实跑 `-h`/`--help`、`-gamedata` 缺值/错参（`stage=arguments`）、`PANTHEON_SCHEMA_MODE=init`（`stage=mode`）及有效单端点 etcd 配置缺 UUID 下省略、合法、空、缺失与坏奖品五类 `-gamedata` 场景精准在建连前拒绝为 `stage=schema_verify` 且零泄露。
- **回退说明**：源码回退至 Roma `aec8a00`，独立包异常时另建空目录整体回退至 R59 独立包（`roomdemo-r59-darwin-arm64.tar.gz`），勿混用各版程序。

### 商品价格与 SKU 启动范围校验（R61）

- **启动校验与运行期对齐**：`gamedata.Load` 在保持 `RechargeProduct` 重复 `ID` 优先校验（允许不同内部 `ID` 共享相同 `ProductID`）与正 `ID` 检查后、`Prize` 检查前，校验每条记录的 `ProductID` 与 `Price` 均在 `1..math.MaxInt64` 范围内（与 `VerifyRecharge` 对齐），拒绝 `0`、缺省零值与 `> math.MaxInt64`（如 `2^63`），失败时报错包含商品 `ID` 与字段名/值并同步清空双层全局状态，修复后重载恢复；不改历史冻结权益、20 次独立抽合并、升级不发奖或 R60 Room 解耦。
- **离线验证与回退**：在独立包临时副本将 `catalog/RechargeProduct.json` 任一记录（含非首行）的 `Price` 或 `ProductID` 改为 `0` 或 `9223372036854775808`（`2^63`）时，`./roomdemo/roma-player --check-progression` 与 `--admin` 均在就绪前非零退出并报告对应商品 `ID` 与字段；改为正边界 `1`/`9223372036854775807`、不同 `ID` 同 SKU 或还原原表后恢复通过，且 `startup/check.py` 与 `--delivery` 回归通过。源码回退至 Roma `e46c7a4`，独立包异常时另建空目录整体回退至 R60 独立包（`roomdemo-r60-darwin-arm64.tar.gz`），勿混用各版程序。

### `settle purchase` 坏表分类与异常订单纯只读核对（R62）

- **坏表分类（`stage=catalog_load`）**：`roomdemo/startup/settle purchase` 加载缺失、空目录、空 `Prize` 或越界 `Price`/`ProductID` 配置表时，经局部日志静默与恢复返回精确单行 `settle startup failed stage=catalog_load`（退出码 `1`、`stdout` 空、零路径/DSN/底层错误/panic 或连接池关闭日志泄露），明确区分于 PostgreSQL 故障（`stage=dependency_init`）与其他未预期 panic（`stage=startup_panic`）；不执行写入，原订单保持原状态不变（仅原 `pending` 订单仍维持 `pending`），`orders`/`settlement_outbox`/`payment_deliveries` 零新增；已取消/仲裁等订单状态检查仍优先于表加载，`delivery-status` 仍降级标 `catalog_checked=false`。
- **最小外置只读配置与权限前提**（将配置文件置于包外受控私有目录，如 `conf=/path/to/readonly-settle-conf`，文件权限 `0600`，**切勿写入真实密码、真实地址或提交进版本库**）：
  - **同 `scope` 约束**：`label.profile`（生产环境通常为 `PROD`）、`label.color` 与 `data.mongo.database` 三元组共同计算 `settlement_scope`，必须与目标 PostgreSQL 库 `settlement_scope` 表中的绑定值完全一致，否则直接返回 `conflict`。三项只读命令均不连接 MongoDB，无需配置 `data.mongo.source`。
  - **最小只读权限**（零写入、零 DDL，均需对应 schema 的 `USAGE` 与 `settlement_scope` 的 `SELECT`）：`delivery-status` 另需 `payment_deliveries` `SELECT`（绕过 `PANTHEON_PAYMENT_DELIVERY`）；`order` 另需 `payment_intents` `SELECT`；`entitlement` 另需 `orders` 与 `payment_intents` `SELECT`。注意 `order` 与 `entitlement` 会校验环境变量 `PANTHEON_PAYMENT_DELIVERY` 格式（未设置、`0` 或 `1` 均合法，非法值以 `stage=config_required` 拒绝）。

```yaml
# $conf/config.yaml（占位样例，按目标环境只读账号与同一 settlement_scope 填写）
label:
  profile: "PROD"
  color: "<color>"
data:
  postgresql:
    source: "host=<pg-host> port=5432 dbname=<pg-db> user=<readonly-role> password=<readonly-password> sslmode=require"
    database: "<pg-db>"
  mongo:
    database: "<mongo-db>"
```

- **原键来源与安全 JSON 约定**：
  - `uid`、`store`（仅 `AppleAppStore` 或 `GooglePlay`）与 `transaction` 必须取自可信服务端记录或原始外部订单源；禁止采信客户端自报 `uid`，禁止猜测或改写原交易号。
  - 每条命令仅从 `stdin` 读取单个不超过 1 MiB 的严格 JSON 对象，拒绝重复键、未知字段与尾随内容；当交易号可能含引号、反斜杠或特殊字符时，使用 JSON 序列化器安全构造输入（例如 `python3 -c 'import json,sys; print(json.dumps({"uid":int(sys.argv[1]),"store":sys.argv[2],"transaction":sys.argv[3]}))' 42 GooglePlay '<original-tx>'`），切勿直接做不转义的 shell 拼接，也禁止把凭据或票据写入命令行参数或日志。
- **空目录解包后直接执行的四条纯只读命令**（在独立包解压目录外层——即当前目录包含 `roomdemo/`——执行；`-gamedata ./roomdemo/catalog` 对 `order`/`entitlement` 不读取表但保留统一调用形式；不推断背包容量，**纯只读核对不执行停写或排空，严禁跳单、自动/手工 `Ack`、盲目重试或改库**）：

```sh
conf=/path/to/readonly-settle-conf

# 1. 查指定玩家队首阻塞概览（空队首时 pending_count=0 且 head 为空）
printf '%s\n' '{"uid":42}' \
  | ./roomdemo/startup/settle -conf "$conf" -gamedata ./roomdemo/catalog delivery-status

# 2. 按原键查队首或目标单（无记录或跨 uid 隔离时返回 order.found=false、order.status="not_found"）
printf '%s\n' '{"uid":42,"store":"GooglePlay","transaction":"<original-transaction-id>"}' \
  | ./roomdemo/startup/settle -conf "$conf" -gamedata ./roomdemo/catalog delivery-status

# 3. 核对订单登记态（payment_intents.state；查无记录时非零退出并在 stderr 输出 not found or unconfirmed）
printf '%s\n' '{"uid":42,"store":"GooglePlay","transaction":"<original-transaction-id>"}' \
  | ./roomdemo/startup/settle -conf "$conf" -gamedata ./roomdemo/catalog order

# 4. 仅当第 3 步 order 明确返回 "state":"settled" 时，才执行 entitlement（内部校验归属与摘要，不输出摘要值，仅返回 JSON product_id/cents/prize）
printf '%s\n' '{"uid":42,"store":"GooglePlay","transaction":"<original-transaction-id>"}' \
  | ./roomdemo/startup/settle -conf "$conf" -gamedata ./roomdemo/catalog entitlement
```

- **结果判读与停手条件**：
  - 步骤 1–2 重点核对 `catalog_checked`、`pending_count`、`head`（无待发单时 `pending_count=0` 且 `head` 为空）与 `order`（无记录或跨 `uid` 返回 `found=false`、`status="not_found"`），明确区分 `frozen_ok`（冻结字段、原始 `prize` JSON 与库内摘要一致）、`proof_valid`（仅已兑现单有效持久化证明，不被现行目录变化否定）及阻塞分类（`blocked_prize`/`blocked_behind_head`/`pending_catalog_unknown`/`corrupt_row`/`proof_conflict`/`not_found`）。
  - 步骤 3 确认 `payment_intents.state`（`pending`/`settled`/`cancelled`/`arbitration`）；**仅 `settled` 才执行步骤 4** `entitlement`，核对返回的 JSON `product_id`/`cents`/`prize` 并与可信外部订单源对照（`pending`/`cancelled`/`arbitration` 或 `not found` 时不得以 `entitlement` 推定权益）。
  - 停手条件：命中 `corrupt_row`、`proof_conflict`、`blocked_prize`、`arbitration`、`catalog_checked=false` 或未知写入结果时立即停手并留存只读记录；纯只读核对本身不执行停写或排空，如需停写、排空或隔离处置，另走运维审批；严禁跳单、`Ack`、盲重试或改库。
- **回退说明**：源码回退至 Roma `b8aea27`，独立包异常时另建空目录整体回退至 R61 独立包（`roomdemo-r61-darwin-arm64.tar.gz`），勿混用各版程序。

### 活跃文档协议口径对齐（R63）

- **纯文档口径修正**：统一区分 R52/R53 历史冻结背景与 R58 顶层 `api/api-client`（`d96efe8`）已冻结的正式协议定义——`ModuleID.Announcement=7`、`ModuleID.Guild=8`、`sequence/announcement.proto`（`AnnouncementSeq.PublicNotice=1`）与 `sequence/guild.proto`（`GuildSeq.GuildCreate=101`/`GuildApply=102`/`GuildApprove=103`/`GuildDetail=104`），并明确指向随包 `roomdemo/contract/` 正式契约文件（`packet/packet.proto`、`module/modules.proto`、`sequence/announcement.proto`、`sequence/guild.proto`、`docs/client-frames.{json,md}` 与 `SHA256SUMS`）。不新增协议定义、不改动代码或生成产物，既有 `Packet` 线格式、模块 `1..6` 与三仓全部 16 个子模块 gitlink 保持冻结不变。
- **空目录离线核验边界**：独立包解包至空目录后，权威契约校验（`(cd roomdemo/contract && shasum -a 256 -c SHA256SUMS)`）与 `python3 -B roomdemo/run.py --mercury`、`./roomdemo/janus-room --downlink`、`python3 -B roomdemo/run.py --guild` 均无需任何外置配置即可离线直接运行；仅 R62 `settle` 针对外部 PostgreSQL 的纯只读人工核对须另备包外受控最小只读配置文件 `$conf/config.yaml`。
- **回退说明**：源码回退至 Roma `910afc0`，独立包异常时另建空目录整体回退至 R62 独立包（`roomdemo-r62-darwin-arm64.tar.gz`），勿混用各版程序。

### 旧 `mercury/cmd` CLI 启动错误保护与离线自检（R64）

- **定位区分（不改既有门面）**：`roomdemo/startup/mercury` 对应旧独立命令行工具 `roma/mercury/cmd`，仅用于按配置文件与游戏表驱动原有 Workshop 流程，**与 R58 公开无全局配置客户端门面 `mercury/client` 及 `python3 -B roomdemo/run.py --mercury` 明确区分**；R64 不新增任何业务命令或启动绕过开关，不改动 `--mercury` 既有门面与协议契约。
- **启动保护与校验顺序**：保留 `-conf`（默认 `mercury/configs`）与 `-gamedata`（默认 `gen/gamedata/json`）默认值及 `env → file` 覆盖顺序；`-h`/`--help` 输出静态用法退出 `0`（`stdout` 空），错参或多余位置参数返回 `stage=arguments` 退出 `2`。启动阶段全程静默日志并以 `startup.Recover` 兜底，依次完成路径非空校验（`config_path`）、一次性快照扫描 `Bootstrap`+`Secret`（`config_load`/`config_scan`/`config_close`）、必填与边界校验（非空标签/日志/网关地址、正数 `first_uid`/`worker_count` 且 `first_uid + worker_count - 1` 不溢出 `int64`、兼容 `server_id=0`、正数心跳与工作间隔及非空密钥项 → `config_required`）、**先加载 `-gamedata`（`catalog_load`）再执行 `security.Init`（`dependency_init`；两者皆坏时优先报 `catalog_load`）**；任一失败仅向 `stderr` 输出精确单行 `mercury startup failed stage=<stage>`（退出 `1`、`stdout` 空、零路径/密钥/原值/堆栈泄露），全部通过并恢复日志后再执行 `xlog.Init`/`core.Init` 与原 Workshop 及信号处理。
- **独立包离线自检**：随包新增真实二进制 `roomdemo/startup/mercury`，`python3 -B roomdemo/startup/check.py` 在空目录零外连、无需任何有效凭据条件下，于保留既有七服务与 Room 双证的同时验证 `mercury` 的 `-h`/`--help`、错参/位置参数、缺失配置目录、坏 YAML、类型错 `label`、缺必填/溢出/零心跳、坏表（`catalog_load`）及合法表配占位坏密钥（`dependency_init`）全单行无泄露，末行输出 `STARTUP_OK`。
- **回退说明**：源码回退至 Roma `10ffc29`，独立包异常时另建空目录整体回退至 R63 独立包（`roomdemo-r63-darwin-arm64.tar.gz`），勿混用各版程序。

### Room 交付层与服务入口解耦对齐（R67）

- **新旧路径与业务边界**：统一移除本文服务清单中 `roma/app/room` 过时的“游戏数据表（`-gamedata`）”外部依赖声明，不动 Room 服务业务代码：
  - **新交付路径（`deploy/`）**：Room 镜像仅保留两层载荷（移除游戏表复制、哈希与 `/gamedata` 层，构建不再读取游戏表目录且校验拒绝任何额外表文件）；默认四服务（含多实例）与扩展六服务配置的 Room 容器启动参数均精确为 `-conf /conf`，保留 `/conf` 直接只读挂载、可写 `/run/pantheon` 控制卷（`emptyDir`）与独立不可变 UUID Secret（`Secret/{name}-uuids`）；Room 镜像内的新 `/startup` 启动器严格匹配 `-conf /conf` 新参数并继续保留 Redis、etcd 与 MongoDB 预检。
  - **旧入口兼容**：正式 Room `/server`（`roma/app/room/cmd/server`）继续保留 `-gamedata` 命令行参数解析与路径基本校验（不访问磁盘目录），确保既有脚本与旧参数调用继续兼容。
  - **保留依赖不变**：Player（三层镜像载荷、游戏表哈希与缺表拒绝、含 `player-init`）、`settle` 三条命令与 R66 购买方配对、旧 `mercury/cmd`（`roomdemo/startup/mercury`）及独立包共享 `roomdemo/catalog/` 均继续保留对游戏数据表的依赖。
- **离线双证与防误判边界**：保留 R60 离线双证及五类路径自检（`python3 -B roomdemo/startup/check.py`）——校验 `room` 二进制不含 `roma/gamedata.Load`/`main.loadGameData`/`roma/gen/gamedata` 符号，同时以 `player` 必含 `roma/gamedata.Load` 作阳性对照，并实跑 `-h`/`--help`、参数/模式拒绝以及省略 `-gamedata`（新路径 `-conf <dir>`）和合法/空/缺失/坏奖品四类旧 `-gamedata` 路径至 `stage=schema_verify`。由于 `player` 实际调用 `gamedata.Load` 晚于 `schema.Verify`，**不能仅凭 `stage=schema_verify` 证明 Player 依赖表或 Room 已解耦**，须结合二进制符号双证以及 `deploy/` 离线配置/载荷/启动器自检（`python3 -B roomdemo/registry/config_check.py`、`python3 -B roomdemo/registry/config_bundle.py` 与 `deploy/` 对应测试）共同确认。
- **回退说明**：Roma 文档回退至 `0356f05`，`deploy/` 按 R67 改前快照还原；若仅本地独立包异常，另建空目录整体回退至 R66 独立包（`roomdemo-r66-darwin-arm64.tar.gz`），勿混用各版程序。

### 本地检查器归并与双标记断言（R68）

- **随包交付与单命令入口**：正式 `build.py` 将纯标准库、包内自足的 `check.py` 一并打包至 `roomdemo/check.py`（不依赖工作区源码、不修改被检包目录、不依赖外层文件）。空目录解包后直接运行 `python3 -B roomdemo/check.py roomdemo`，同时保留原有调用方式与 `--scope r54|r55`（`r54` 与 `r55` 不追加 `full` 范围的新增检查）。
- **`full` 归并范围与严格断言**：在既有全部本地检查基础上串联五项检查并收紧 `--delivery` 断言：
  - `contract/SHA256SUMS`：固定 6 文件清单（`docs/client-frames.json`、`docs/client-frames.md`、`module/modules.proto`、`packet/packet.proto`、`sequence/announcement.proto`、`sequence/guild.proto`），严格核对字典序排序、LF 行尾、64 位小写 hex 实际 SHA-256 及磁盘文件精确集合（拒绝缺漏、重复、多余文件/目录、符号链接与路径越界）。
  - `roomdemo/startup/check.py`：精确核对 8 项 `startup ok: <target>` 与末行 `STARTUP_OK`，并验证拒绝 `--unexpected`。
  - `--guild-health` 与 `--mercury`：核对互斥冲突、关键里程碑/唯一末行标记（`GUILD_HEALTH_OK` / `MERCURY_OK`）、坏参拒绝及缺少二进制拒报。
  - `--check-progression`：允许 `PROGRESSION WARNINGS 0` 及合法非零告警数（行数与末行总数精确匹配且格式严格），拒绝伪后缀、前导零、错数与额外参数。
  - `--delivery`：允许前置业务输出，但末两行必须依次且唯一为 `DELIVERY_DIAG_OK` 与 `DELIVERY_OK`（拒绝单标记、倒序、间隔、重复、伪后缀及 CRLF）。
- **原始字节换行保护与脱敏失败摘要**：子进程输出先按原始字节捕获再解码，保留 `\r`/`\r\n` 防止伪行尾通过；CLI 失败仅向 `stderr` 输出固定摘要行并退出 `1`，不回显原始异常、子进程输出或路径。
- **边界与回退**：本项仅为本地离线归并检查器，不新增在线门槛或生产门；外层发行包 `SHA256SUMS` 前后不变性由包外验收核对。Roma 源码回退至 `6160b4c`，独立包异常时另建空目录整体回退至 R67 独立包（`roomdemo-r67-darwin-arm64.tar.gz`），勿混用各版程序。

### Mercury 真实 TCP Dialog 帧释放与停机闭环（R69）

- **子模块与正式 Worker 修复边界（`roma/deps/fabrica-net`、`roma/mercury/internal/worker`）**：基于 Roma 实际固定谱系修复 `Dialog` 接收循环逐帧释放（单帧 helper `defer` 非空 `free`、解密结果一律独立拷贝、释放后再可取消入队）与停机收尾时序；保留 `xnet.ClientDialog` 接口不变，新增可选方法 `WaitAuthedContext(ctx context.Context) error`，普通 `Send` 未认证立即拒绝，认证失败锁存明确错误。`BaseClient` 同步登记启动并互斥防重复 `Start`，`TCP` 使用 `net.Dialer.DialContext` 且移除多余超时监听，`Stop` 取消在途拨号与连接、并发共用完成结果并按各自 `ctx` 等待、禁止晚发布。正式 `Worker.Exchange`/`sendContext` 在递增序号前对支持 `WaitAuthedContext` 的 `Dialog` 与等待回复共用单次原预算，发前取消或认证失败不推进序号、不标失同步，迟到握手不发出已取消请求，后续有效请求可正常发送。不直接替换顶层 `fabrica-net` 仓，不改协议与默认时效。
- **随包真实回环 TCP 闭环（`roma-room --mercury`）**：在保留原 `--mercury` 命令行契约、两行十六进制公告输入、进程内公会与 R65 失同步恢复演练及唯一末行输出 `MERCURY_OK` 不变的前提下，追加本机 `127.0.0.1:0` 最小对端帧传输适配（仅复用既有 `Packet` 握手与帧编解码，去除宿主认证轮询与额外时限），直接经由真实 `tcp.NewClient → fabrica-net Dialog → 正式 mercury/client.Client → 真实 guild.Runtime` 完成两类闭环：
  1. 正常收发闭环：正式 `Worker.Exchange` 同步等待认证后完成双 UID 公会四操作、连续公告与旧推送按序交付、真实 TCP 空闲公告接收、停机后 `Dialog.Receive()` 干净关闭与 `guild.Runtime.DrainResult()` 快照版本核对。
  2. 握手拒绝闭环：对端返回错配握手帧时经正式路径返回明确认证拒绝错误且 `SentCount() == 0`，绝不误报成功。
- **离线验证与回退**：R69 中间交付采用自足 `roomdemo/` 目录（不附 `.tar.gz`），复制到干净目录后直接在其父目录运行 `python3 -B roomdemo/check.py roomdemo` 或 `python3 -B roomdemo/run.py --mercury` 即可覆盖上述真实回环 TCP 闭环；本地回环演示仅替代外部网络与持久化依赖，不宣称外部生产网络或高并发压测容量。Roma 源码回退至 `b472d2f`（含原 `deps/fabrica-net` `cd6cd0f`），若仅本地交付目录异常，另建空目录整体回退至 R68 独立包（`roomdemo-r68-darwin-arm64.tar.gz`），勿混用各版程序。

### 公会跨侧开关错配隔离（R70）

- **跨侧错配精准降级（Janus `classifyBindRecvErr`）**：当 Janus 启用 `PANTHEON_GUILD=1` 而目标 Roma Room 未启用公会时，Room 在公会 `Bind` 阶段返回 gRPC `FailedPrecondition` 且消息精确为 `"guild disabled"`。Janus 仅在 `classifyBindRecvErr` 公会绑定接收阶段精确匹配该错误，走既有 `GuildCodeUnavailable`（`code=5`）响应并驱逐本次绑定、不做重试，绝不拆断整条玩家连接，也不泛化吞掉其他 `FailedPrecondition` 错误；其余协议、路由与 `--guild`/`--guild-health` 行为保持不变。
- **随包组合验证与检查器断言**：R70 中间交付直接提供独立自足的 `roomdemo/` 目录（不附 `.tar.gz` 归档，复制到全新空目录后于父目录运行）。复用既有 `python3 -B roomdemo/run.py --player`（对应 `janus-room --player-journey`，沿用双下游与原有首尾输出），仅在该组合演示的 `demoGateway` 玩家分支启用公会并赋予正 `SID`，对接关闭公会的 `roma-room`：在首个房主连接关闭前验证一次公会请求返回 `code=5`，再在同一连接上验证一次 Room 操作与一次 Player 心跳均成功，最后由 `janus-room` 精确单独打印一行 `GUILD_DISABLED_ISOLATION_OK`（不由宿主或 Python 脚本代答）。`python3 -B roomdemo/check.py roomdemo` 在保留全部原有 `--player` 断言的同时，严格校验 `GUILD_DISABLED_ISOLATION_OK` 恰出现一次独立行（缺漏、重复或前后缀均拒绝）。
- **边界与回退**：本地 `--player` 仅使用本机回环与进程内内存存储，不构成真实生产集群验收；正式环境仍须按双端协同开关与既有停用顺序操作。源码回退基线为 Janus `96a4bbd`、Roma `a0f5ace`；若仅本地交付目录异常，另建空目录整体回退至 R69 自足交付目录，勿混用各版程序。

### 网关直连广播慢端防护与上游下游恢复（R71）

> 历史适用范围说明：本节记录 R71–R74 阶段（仅挂接 TCP 会话、双标记 `DOWNLINK_SLOW_OK` → `DOWNLINK_OK`）的设计、检查契约与回退基线；自 R75 起同一 `./roomdemo/janus-room --downlink` 与 `roomdemo/check.py` 已扩展至 TCP/WS/KCP 三传输并强制校验三标记 `DOWNLINK_SLOW_OK` → `DOWNLINK_TRANSPORT_OK` → `DOWNLINK_OK`，现行契约详见 [网关直连广播多传输接入（TCP/WS/KCP）与三标记核对（R75）](#网关直连广播多传输接入tcpwskcp与三标记核对r75)。

- **真实路径与生产调度**：直连广播继续走冻结单帧公告契约（`mod=7, seq=1, obj=0, data_version=0`）与原生产链路：上游 Broadcaster 经正式 `Publisher.BroadcastWithReport` 按静态顺序逐网关单次有界调用 Janus gRPC `PushService.Push`（无业务重试，不回落 Redis）；下游 Janus 对经正式会话链路（`Auth → OnConnected → RegisterPublication → RegisterBroadcastWorker`）登记的已认证 TCP 会话执行有界慢端防护调度，满队慢端通过 `PushGuarded` 实际等待队列或期限并各自仅尝试一次，不阻塞同网关正常快速 TCP 会话入队，最终由正式服务端汇总真实 `x-pantheon-queued`/`x-pantheon-failed` trailer 并分类为 `partial`（或触发真实截止后返回 `unknown`），绝不在演示宿主合成回执或替代调度/分类。
- **随包三步验证与内部兄弟 CLI**：R71 中间交付直接提供独立自足的 `roomdemo/` 目录（不附 `.tar.gz` 归档，复制到全新空目录后于父目录运行）。保留公开入口 `./roomdemo/janus-room --downlink` 原有前两步（`roma-broadcast --downlink` `"公告一"` `DOWNLINK_SENT` 与 `--downlink-partial` `"公告二"` `DOWNLINK_PARTIAL`）及既有 CLI 不变，新增第三步：
  1. 复用双网关，在 `gw2` 注册 16 个受控预填满队列的慢端 Worker（独立 UID 与生命周期 `ctx`，经正式 `Auth → OnConnected → RegisterPublication → RegisterBroadcastWorker` 注册，仅作为受控传输依赖边界替身，结束按原 Worker 引用 `UnregisterBroadcastWorker` 并取消 `ctx`），正常真实 TCP 客户端保持在线接收。
  2. 调用同目录仅回环兄弟命令 `./roomdemo/roma-broadcast --downlink-slow 127.0.0.1:<port1>,127.0.0.1:<port2>`（复用既有双网关回环参数校验），经正式 `BroadcastWithReport` 发送 `"公告三"`，严格要求 `rpcErr` 非 `nil`、非 `ErrUnavailable` 且按网关回执严格等于 `[queued,partial]`，通过后输出唯一独立行 `DOWNLINK_SLOW_PARTIAL`。
  3. Janus 独立核对真实 TCP 正常客户端 `c1`/`c2` 各实收 `"公告三"` 一次、16 个满队慢端各恰好尝试一次、错色/错区客户端零投递且无重发，输出唯一独立行 `DOWNLINK_SLOW_OK` 后仍以唯一末行 `DOWNLINK_OK` 退出 `0`。
  4. `python3 -B roomdemo/check.py roomdemo` 在保留原有 `DOWNLINK_OK` 与 `--downlink` / `--downlink-partial` 参数拒绝校验的同时，强制校验 `DOWNLINK_SLOW_OK` 为位于末行 `DOWNLINK_OK` 之前的唯一独立 LF 行（缺漏、重复、前后缀、倒序或 CRLF 均拒绝），并补充 `roma-broadcast --downlink-slow` 缺参、多参、非回环地址及异常标记泄露反例校验。
- **上游与下游恢复行为**：
  - **上游恢复（Broadcaster 与调用方）**：收到 `partial`（非 `OK`、非 `ErrUnavailable` 且具备完整有序回执）或真实截止触发的 `unknown` 时，禁止自动重试或回落 Redis，避免正常客户端重复收包；静态清单模式下，上游可依据 `BroadcastWithReport` 按固定配置顺序排列的回执区分已成功入队的 `queued` 网关与受影响的 `partial`/`failed`/`unknown` 网关，待下游慢端问题解除后由上层业务决定是否发布新公告（R76 动态发现模式下回执无网关身份与快照版本、不能据此定位具体失败网关，见 [全服公开广播动态网关发现（R76）](#全服公开广播动态网关发现r76)）。
  - **下游恢复（Janus 网关）**：单个或局部慢端队列满/背压仅影响受阻会话入队，不阻断同网关正常快速会话的公告接收，也不破坏该网关的注册、房间或玩家绑定流；当慢端恢复读取、断开重连或完成 `UnregisterBroadcastWorker` 注销后，后续直连公告自动恢复正常全量 `queued`，无需重启网关或中断健康会话。
- **边界与回退**：随包 `--downlink` 第三步以 16 个受控预填满队列 Worker 替代 OS 大缓冲与灌流量，不依赖真实外网或高并发压测；确定性 500ms/3s 慢前快后时序、精确计数及真实截止 `unknown` 由源仓核心单元测试独立覆盖。正式环境切回默认 Redis 发布仍须**先停 Broadcaster 直发（移除 `PANTHEON_BROADCAST_GATES`），再停 Janus 接收（移除 `PANTHEON_GATE_BROADCAST_CALLERS`）**；源码回退基线为 Janus `a1eee5b`、Roma `d502d03`，若仅本地交付目录异常，另建空目录整体回退至 R70 自足交付目录，勿混用各版程序。

### 在线自动发货冗余查询治理（R72）

- **可选探测接口与每秒查询节奏**：保持原有 `settlement.DeliveryStore` 接口不变，新增可选接口 `settlement.PendingProbe`（`HasPending(ctx context.Context, uid int64) (bool, error)`），在 PostgreSQL 侧复用 `payment_deliveries_pending(scope,uid,seq) WHERE state='pending'` 部分索引执行轻量 `EXISTS` 查询。**在线周期仍保持每秒查询一次**，不改变登录延迟可见、单键串行顺序、在线到账时效、MongoDB 存储格式或客户端传输协议。
- **激活内确认回执记忆与同轮冲突复核**：仅当不可变 `DeliveryReceipt` 在当前激活内经 PostgreSQL 精确确认后，Player 才在内存中保留该回执的完整深拷贝（不落盘；普通业务保存保留，重载、换主接管、CAS 提交新订单证明或冲突/未确认时清空）。此后的空闲周期 tick 每秒仅调用一次 `HasPending` 轻探测（每 5 个空闲 tick 精确 5 次 `HasPending`，零 `Get`、零 `NextPending`、零 `Ack`、零额外保存）。一旦 `HasPending` 发现新待发单，**同一轮**立即重新对原 `DeliveryReceipt` 执行 `Get` 对账防冲突，确认无冲突后再调用 `NextPending` 推进；若发现证明冲突则清空内存确认并阻断推进。未实现 `PendingProbe` 的存储仍沿用原确认加拉单路径。
- **围栏、恢复与不回填不变式**：登录、重载/换主与刚完成 `Ack` 确认的当轮仍直接查单；每次外部存储调用前复核当前激活写权有效（失权返回 `ownership.ErrFenced` 且不再发请求），继续处理 `Save`/`Ack` 结果未知重读与旧主迟到 `Ack` 隔离，历史未入队旧档不回填。
- **随包离线核对与回退**：R72 中间交付提供独立自足的 `roomdemo/` 目录（不附 `.tar.gz` 归档，复制到全新空目录后于父目录运行）。`./roomdemo/roma-player --delivery` 复用正式 `life.Worker` 与外部存储替身计数/故障注入（不代答），在保留登录/在线兑现、重载查证（余额、证明与零额外保存）、满仓保留恢复、未知 `Save`/`Ack`、换主接管与只读诊断的基础上，核对空闲期实际 5 次轻量探测零重复重查询、探针故障恢复、下次到账同轮 `Get` 复核及冲突阻断，末尾保持唯一相邻双标 `DELIVERY_DIAG_OK` 与 `DELIVERY_OK`（`python3 -B roomdemo/check.py roomdemo` 沿用既有双标断言）。真实 PostgreSQL 索引与 SQL 语义由源仓 `-tags=localpostgres` 单元测试覆盖，不宣称真实支付渠道验收。源码回退基线为 Roma `6456799`（停用或回退自动兑现前须先停写排空并保留待发队列与历史标记），若仅本地交付目录异常，另建空目录整体回退至 R71 自足交付目录，勿混用各版程序。

### 服务端权威选服与错服隔离（R73）

- **启动固定区服与三仓权威校验**：统一由启动环境变量 `PANTHEON_SID` 固定服务所属逻辑服（未设置默认 `1`，显式设置须为规范正 `int64`，含显式 `1`，非法值拒绝启动）；四仓协议、子模块、依赖及 `UID` 主键保持不变，公会同色共享保留。Lares 仅接受可选单个规范 `x-pantheon-sid` 且等于本服并签发正票；Janus 在受信内部边界按授权域严格校验（客户端 `CS` 须为 `0` 或与票据 `sid` 一致，旧零票仅在本服未设且 `CS=0/1` 时兼容映射 `1`）；Roma 旧零档仅在本服 `1` 兼容。
- **随包编排与防泄露契约（`run.py --sid`）**：R73 中间交付在独立自足 `roomdemo/` 目录新增打包 `lares/app/account/cmd/accountdemo`（`roomdemo/lares-account`，整包共 60 个文件）。`python3 -B roomdemo/run.py --sid` 仅做进程编排与脱敏检查，不代跑业务逻辑：
  1. 以 `PANTHEON_SID=7` 与 `PANTHEON_SID=1` 分别启动两个 `roma-player --sid-journey`，核对两路回环 `READY <addr> <boot>`。
  2. 在内存中生成随机 32 字符小写十六进制 AES 密钥（32 字节 ASCII 直接作密钥，不 hex 解码），经匿名管道 stdin 传给 `PANTHEON_SID=7` 的 `lares-account --sid`；核对单行 LF JSON（`uid=1114368`、`color="blue"`、`sid=7`、非空 `login_token` 与 `reissued_token`）后，将同一 32 字符密钥与原样单行 JSON 经匿名管道 stdin 交给 `PANTHEON_SID=7` 的 `janus-room --sid --addr <7服addr> --boot <7服boot> --wrong-addr <1服addr> --wrong-boot <1服boot>`。票据与密钥严禁落盘、写日志或进入环境变量与命令行参数。
  3. Janus 经正式加密 TCP 完成 `login_token`（`CS=0`）登录、改名 `Nova73`、心跳与断线，再以 `reissued_token`（`CS=7`）重连重读，并核验错服下游拒绝及错票后原连接仍可用，末行唯一输出 `SID_OK 7`。
  4. 向两路 `roma-player --sid-journey` 发送 `STOP\n` 后核验 7 服两次独立激活保存（末行 `SID_SAVED 7`）、1 服零玩家写入（末行 `SID_REJECTED 1`），最终由 `run.py --sid` 输出完成行与末行 `SID_OK 7`；超时或异常时自动清理所有子进程。`python3 -B roomdemo/check.py roomdemo` 在默认 `full` 范围纳入 `--sid` 互斥冲突、全流程、缺二进制拒报及三端坏参/防回显检查（`--scope r54|r55` 保持隔离）。
- **边界与回退**：本地 `--sid` 使用本机回环与内存存储，不替代真实多区部署或生产账号库验收。源码回退基线为 Roma `77b9fc5`、Janus `f418ea2`、Lares `3aea467`；若仅本地交付目录异常，另建空目录整体回退至 R72 自足交付目录，勿混用各版程序。

### 多服隔离与受控跨服只读（R74）

- **显式多服开关与数据隔离前提**：仅当显式设置环境变量 `PANTHEON_MULTI_SID=1` 时启用多服模式；未设置时保持原单服数据库名、角色与契约（含显式 `PANTHEON_SID=7`），且单服禁止开启跨服只读。多服仅面向新部署：SID `1` 沿用 `pantheon`，SID `>1` 使用独立 MongoDB 库 `pantheon_sN` 与独立初始化角色 `pantheon_sN_init`（强校验 URI、权限、集合身份与 `schema init/verify`），共享 PostgreSQL 由 `1` 服单次初始化，其余服先只读校验已有 PG 再初始化独立 MongoDB；PG 目录与 Redis 普通房间目录均按库名隔离；公会主库核对本服期望库且公会专库保持同色共享。严禁旧非 `1` 存量自动切换或迁移，明确禁止在旧域开启多服；多服模式（含 `1` 服）显式拒绝未按服隔离的旧订单、交易/发货与独立 `settle` 入口，保留原单服兼容。范围仅限 R74，不包含 R75–R76。
- **目录域隔离（`janus.gate.interface.sid.<N>`）**：仅在显式 `PANTHEON_MULTI_SID=1` 下，Janus、目录客户端与 Broadcaster 使用按服网关目录域 `janus.gate.interface.sid.<N>`（覆盖 `Set`、`RenewSelf`、`Get`、`BatchGet`、路由缓存与客户端目录）；单服模式（含未开启多服但显式设置 `PANTHEON_SID=7`）继续沿用原目录键 `janus.gate.interface`。
- **精确 SID 注册元数据、发现兼容与按服探测**：
  - `validInstance` 精确校验公共 6 键（`svc`、`ver`、`profile`、`color`、`node`、`pantheon.boot`）：`Player` 增加规范正 `int64` 的 `pantheon.sid`（共 7 键）；`Room` 增加 `pantheon.sid` 与 `pantheon.shard`/`pantheon.shards`（共 9 键）；严格拒绝缺键、替换键、额外键及非规范/非法字段。旧无 `pantheon.sid` 元数据的服务发现实例默认兼容为 `SID=1`。`Janus` 自身注册保持 6 键不变；`Broadcaster` 单服保持 6 键，多服模式按单服进程绑定并在公共 6 键基础上增加 `pantheon.sid`（共 7 键）。
  - `deploy/` 保持既有 DEV 固定单服拓扑（SID `1`）：仅 `player`（7 键）与 `room`（9 键）增加 `pantheon.sid="1"`，`broadcaster`（DEV 单服）、`gate`、`account`、`notice` 保持 6 键不变并拒绝缺失、替换、额外及非法字段。
  - 探测 `target` 保留所属 `SID`，`reportBatch` 按 `SID` 选择健康 witness：当 1 服全部探测失败、7 服健康时，1 服因无健康 witness 产生零失败票（保留 1 服本服不就绪语义），7 服正常签发报告；同时保留既有跨服探测、本服准入与已关闭节点 witness 语义。
- **Broadcaster 多服配置与信任边界**：
  - 明确区分 Broadcaster 选路/分服归属 `SID`（进程所属服，用于多服实例注册、按服发现与目录域 `janus.gate.interface.sid.<N>`）与旧静态公开广播目标 `SID`（`BroadcastRequest.Sid` / `x-pantheon-sid`，由 `xcontext.CtxSID` 携带）。
  - 严格区分单服（无分服路由 `SID`）与多服（带分服路由 `SID`）、目录命名及双端准入；未认证或缺失/非法 `SID` 的多服调用绝不回落至单服路径。
  - 多服模式（`PANTHEON_MULTI_SID=1`）禁用 Broadcaster HTTP 业务入口；仓内官方客户端（`roma/pkg/client/broadcaster`）通过 `NewConnFromEnv`（读 `PANTHEON_MULTI_SID`）或 `NewConnWithMode(..., true)` 开启多服模式，并在调用 `Publisher.Push`/`Multicast`/`Broadcast`（含 `*WithReport`）前通过 `broadcaster.WithTargetSID(ctx, sid)` 传入唯一正选路 `SID`：由 `Publisher` 自动注入单值 gRPC 头 `pantheon-broadcaster-sid`（拒绝调用方预置该头、缺省、非正数或冲突的 `WithTargetSID`），并按同 `color` + `pantheon.sid` 发现目标 Broadcaster（忽略无 `pantheon.sid` 的单服实例），服务端严格校验该单值头为规范正 `int64` 且与本服 `SID` 一致。单服模式（默认 `NewConn` 或未启用 `PANTHEON_MULTI_SID=1`）不得调用 `WithTargetSID(ctx, sid)`（传入会直接报错拒绝），亦拒绝携带 `pantheon-broadcaster-sid` 与发现带 `pantheon.sid` 的多服实例。
  - 选路号与公开广播目标号分离示例：多服模式下若需经 1 服 Broadcaster 发起目标为 7 服的静态公开公告，调用方通过 `broadcaster.WithTargetSID(ctx, 1)` 指定 Broadcaster 选路归属服（生成 `pantheon-broadcaster-sid: 1` 用于发现与服务端准入），同时通过 `xcontext.CtxSID` 传入公开公告目标服 `7`（由 `Publisher.Broadcast` 写入 `BroadcastRequest.Sid=7` 并继续映射为直连网关范围头 `x-pantheon-sid`）；单服模式下仅使用 `xcontext.CtxSID` 传公开公告目标服，不调用 `WithTargetSID`。
  - 旧静态公开广播直连（`PANTHEON_BROADCAST_GATES` / `PANTHEON_GATE_BROADCAST_CALLERS`）保持既有直连 IPv4 白名单、作用域（`x-pantheon-color`/`x-pantheon-sid`）、单服语义与按网关尾部回执约束不变。
  - 上述通信建立在受信隔离内网边界之上，由上游完成业务鉴权，不宣称可防御已沦陷内网中的伪造调用。
- **按服服务发现与有向跨服只读**：Janus 普通服务发现、首选、重定向与缓存严格按 `SID` 匹配（无元数据兼容 `1`，非法值丢弃），仅公会保留同色跨服。跨服只读采用客户端 `UserSeq.CrossServerProfile=5`（独立 `message/cross_server_profile.proto`：`CSCrossServerProfile{target_sid}` 与 `SCCrossServerProfile{code, target_sid, name}`，无 `uid`/`gender`，不动 `Packet`）与服务间独立同包 `CrossServerProfileService.ReadCrossServerSelfProfile` Unary RPC（不动 `TunnelService`），两端仅认显式有向边（如 Janus `1` 服 `PANTHEON_PROFILE_TARGETS=7`、Roma `7` 服 `PANTHEON_PROFILE_SOURCES=1`，默认关闭，规范去重正服号并拒绝同服）。网关由已认证会话提取 `UID=OID`、源 `SID`、色与可信 Gate 身份，目标端在 `ExecuteEvent` 前独立分流校验原始单值元数据与目标域，仅只读主库已提交本人昵称、不触发目标服激活或写入，超时 `2s` 不回退并带连接换代保护与准入排空。
- **随包编排与防泄露契约（`run.py --multi-sid`）**：R74 中间交付沿用独立自足 60 文件 `roomdemo/` 目录（完整保留 R73 `--sid`）。`python3 -B roomdemo/run.py --multi-sid`（与全部其他模式互斥）仅做进程编排与脱敏核验，不在宿主代跑身份授权逻辑，失败绝不输出票据或密钥：
  1. 以 `PANTHEON_MULTI_SID=1` 启动两路 `roma-player --multi-sid`：`1` 服仅设 `PANTHEON_SID=1`（不设 `PANTHEON_PROFILE_SOURCES`），`7` 服设 `PANTHEON_SID=7` 与 `PANTHEON_PROFILE_SOURCES=1`；分别核验回环 `READY <addr> <boot>` 且地址不冲突。
  2. 在内存中生成随机 32 字符小写十六进制 AES 密钥（32 字节 ASCII 直接作密钥，不 hex 解码），经匿名管道 stdin 传给未设 `PANTHEON_SID` 的 `lares-account --multi-sid`；严格核对依序输出 `SID=1` 与 `SID=7` 两行 R73 格式 JSON（同一 `uid=1114368`、`color="blue"`、非空 `login_token` 与 `reissued_token`）后，将同一密钥与原样两行 JSON 经匿名管道 stdin 交给仅设 `PANTHEON_MULTI_SID=1` 的 `janus-room --multi-sid --addr <1服addr> --boot <1服boot> --peer-addr <7服addr> --peer-boot <7服boot>`。
  3. Janus 进程内以正式双网关（1 服允许目标 7，7 服不允许反查）经正式加密 TCP 完成同账号 `UID=1114368` `blue` `zone=1` 两服同时登录，分别改名 `NovaOne` 与 `NovaSeven`，断开首连后双双以 `reissued_token` 重连冷读并保持连接，`1→7` 受控只读本人真实已提交昵称 `NovaSeven` 成功且目标服零额外激活/写入，逆向 `7→1` 被拒且原连接可用，双边心跳后停服，末行唯一输出 `MULTI_SID_OK 1 7`。
  4. 向两路 `roma-player --multi-sid` 分别发送 `STOP\n` 并核验停服末行 `MULTI_SID_SAVED 1` 与 `MULTI_SID_SAVED 7`，最终 `run.py --multi-sid` 输出完成行与末行唯一 `MULTI_SID_OK 1 7`；超时或异常自动清理全部子进程。`python3 -B roomdemo/check.py roomdemo` 在默认 `full` 范围纳入 `--multi-sid` 互斥冲突、全流程、缺二进制拒报及三端坏参/禁设 `PANTHEON_SID`/防回显检查（`--scope r54|r55` 与 R73 `--sid` 保持隔离不变）。
- **边界与回退**：本地 `--multi-sid` 使用本机回环与内存存储，不替代真实多库部署、独立权限预置或生产集群验收。源码回退基线为 Roma `744c3c3`、Janus `3854525`、Lares `cb4bb8d`、`api/api-client` `d96efe8`、`api/api-server` `dfcbed1`；若仅本地交付目录异常，另建空目录整体回退至 R73 自足交付目录，勿混用各版程序。

### 网关直连广播多传输接入（TCP/WS/KCP）与三标记核对（R75）

- **统一三传输挂接与不变量**：R75 仅涉及 Janus 与 Roma（保持 Janus `deps/fabrica-net` `247dba6`、Roma `deps/fabrica-net` `7567678`、公开公告协议 `mod=7, seq=1, obj=0, data_version=0` 及其他仓位不变）。Janus 统一经正式 `afterBroadcastConnect`/`afterBroadcastDisconnect` 挂接 TCP、WS、KCP 三传输（共用同一 `Service`）：连接建立后先 `RegisterPublication` 再 `RegisterBroadcastWorker`，任一步失败不得残留登记；断连时按 Worker 引用精确注销；完整保留原会话授权、WS Origin 校验、跨协议同 UID 换代 guard（`PushGuarded`/`BeforeWrite`）与 R71 有界工作池。
- **复用 `--downlink` 三步与端口分配**：不新增 CLI 参数，复用 `./roomdemo/janus-room --downlink` 与同目录 `roma-broadcast` 静态双网关原三步；端口采用方案 2（TCP/WS 含首次在内最多尝试 3 次，仅遇 `EADDRINUSE` 在清理成功后至多重试 2 次；KCP 构造即绑定 `:0` 取实际地址，处理上下文取消并按逆序清理）：
  1. `gw1` 在原匹配 TCP 之外增加同域（`blue`/SID `1`）不同 UID 的真实 WS（原生帧）与 KCP（单 smux 流）客户端，三协议与原 TCP 共用同一 `Service`；第一步 `roma-broadcast --downlink` 发送 `"公告一"`，`gw1` 三端（TCP/WS/KCP）与 `gw2` 真实 TCP 各解密核验 `mod=7, seq=1` `"公告一"` 恰一次；随后真实断开 `gw1` WS 并等待广播登记数下降。
  2. 第二步 `roma-broadcast --downlink-partial` 将 `gw2` 替换为未监听端口发送 `"公告二"`，核对 `[queued,unknown]`、无重发以及 `gw1` 剩余 TCP 与 KCP 各实收一次（已断开 WS 零投递）。
  3. 重连 `gw1` WS 后执行第三步 `roma-broadcast --downlink-slow` 发送 `"公告三"`：`gw1` TCP、重连 WS、KCP 三端与 `gw2` 真实 TCP 各实收一次，保留 `gw2` 16 个受控预填满队列慢端 Worker 各尝试一次与 `[queued,partial]` 回执，原错色/错服（同 Zone 不同 SID）对照端全程零投递，证明健康端不受单端慢或断连影响。
- **三标记严格断言与历史 R71 适用范围**：`./roomdemo/janus-room --downlink` 退出 `0` 时必须按严格顺序输出三个唯一独立 LF 标记 `DOWNLINK_SLOW_OK` → `DOWNLINK_TRANSPORT_OK` → 末行 `DOWNLINK_OK`；任一失败、坏参、缺失兄弟程序 `roma-broadcast` 或 `janus-room --help` 均严禁输出上述任一成功标记。`python3 -B roomdemo/check.py roomdemo` 在默认 `full` 范围强制校验三标记唯一性、独立行、LF 行尾与严格顺序（拒收缺失 `DOWNLINK_TRANSPORT_OK` 的旧 R71 双标记输出、重复、前后缀、倒序、CRLF/非 LF 分隔符与错误路径标记泄露，并保留原有 `janus-room`/`roma-broadcast` 全部坏参负例；`--scope r54|r55` 保持隔离不变）。历史 R71 章节与双标记检查仅适用于回退至 R71–R74 时期。
- **真实回环、满队边界与回退**：随包 `--downlink` 中 `gw1` 的 TCP/WS/KCP 与 `gw2` 的 TCP 均走真实本机回环握手与原生帧/smux 收发，`gw2` 的 16 个满队慢端仍为受控队列满边界替身（替代 OS 大缓冲灌流量），禁止 P10 与外部网络；跨协议同 UID 换代、非法 WS Origin、端口争用、错域与慢/断清理反例以及确定性 500ms/3s 慢端时序由 Janus 源仓测试覆盖，不以本地回环替代生产网络验收。R75 阶段沿用独立自足 `roomdemo/` 目录交付（不附 `.tar.gz`，本节覆盖静态直连双网关 2 目标 + 2 对照端与三标记回归，自 R76 起继续完整保留并与独立动态发现入口 `--downlink-discovery` 并行）；R75 源码回退至 R74 基线为 Janus `9e1aa9a`、Roma `ed8784d`（Lares `c50ad66`、`api/api-client` `c1092da`、`api/api-server` `efeec52`），本地交付目录异常时另建空目录整体回退至 R74 自足交付目录，切勿混用各版程序。

### 全服公开广播动态网关发现（R76）

- **冻结方案（B+2 与每批快照）与不变量**：R76 仅涉及 Janus 与 Roma，保留 Janus 真实 6 键（`svc`、`ver`、`node`、`profile`、`color`、`pantheon.boot`）与 6 端点注册、`deploy/`、公开公告下行契约（`mod=7, seq=1, obj=0, data_version=0`，1–1024 字节无控制符 UTF-8 纯文本）及子模块指针不变（Janus `deps/fabrica-net` `247dba6`、Roma `deps/fabrica-net` `7567678`）。通过显式环境变量 `PANTHEON_BROADCAST_DISCOVERY=1` 开启全服公开广播动态网关发现（默认关闭）：显式空值、非法取值或与静态 `PANTHEON_BROADCAST_GATES` 并存均在依赖初始化前拒绝启动；两项均未设置时沿用默认 Redis `gate.broadcast.message`。
- **作用域、多服约束与信任边界**：
  - 不承诺在发现层按 `SID` 过滤网关实例。动态发现模式仅匹配当前进程所属 `profile` 与 `color`，且要求公开公告目标 `SID` 为合法正数。
  - 多服模式（`PANTHEON_MULTI_SID=1`）下，动态发现模式同时强制路由头 `pantheon-broadcaster-sid` 与公告目标 `SID` 均等于 Broadcaster 进程自身 `SID`（旧静态 `PANTHEON_BROADCAST_GATES` 跨服指定目标 `SID` 行为保持不变）。
  - 因发现层不按 `SID` 过滤，同色不同服网关在动态模式下可能收到直连推送 RPC；无匹配会话时返回 `empty`，绝不会向不同 `SID` 会话投递公告。正式部署须满足同域信任前提，并确保同色网关共享一致的 `PANTHEON_GATE_BROADCAST_CALLERS` 直连 IPv4 白名单。
- **每批一致快照、并发派发与回执语义**：
  - 冻结 Roma `data` 层接口 `GateSnapshotSource`（`Get(context.Context, string, ...clientv3.OpOption) (*clientv3.GetResponse, error)`，由正式 `*clientv3.Client` 满足）与 `NewDiscoveryGateDispatcher(src GateSnapshotSource, profile, color string, multiSID bool, sid int64) (*GateDispatcher, func(), error)`。
  - 每批公开广播复用既有 etcd 客户端对 `/microservices/janus.gate.interface/` 前缀加 boot 键执行一次有界全量读取，绝不静默丢弃损坏的目标记录：要求 `lease > 0`、值为 `json.Marshal(registry.ServiceInstance)`，拒绝 `nil`、分页截断或损坏记录，严格校验身份字段与唯一规范 `IPv4:port` gRPC 端点；遇重复、冲突、匹配超过 16 个网关、空集合或超时均返回 gRPC `Unavailable` 且不附结果 trailer（`x-pantheon-gates` 与 `x-pantheon-results` 均无，客户端对应 `downlink.ErrUnavailable`），绝不回落 Redis；匹配网关按 `boot` 升序稳定排序（最多 16 个）。保留启用期 HTTP `POST /broadcast` 返回 501、准入与排空行为。
  - 单批内并发向各匹配网关推送（单网关默认 `3s` 超时、禁用代理、无重试、各单推一次），批次结束后关闭本批全部连接；单网关不可达（`unknown`）不阻塞同批健康网关，下一批重新读取新快照。动态模式尾部回执仅按该批快照的 `boot` 升序给出各网关状态，不含网关身份（`boot`/地址）或快照版本，仅凭回执或事后重读注册中心均不能定位具体失败网关，且严禁自动重发。明确区分已摘除注销（下批不再选中）与快照后不可达（本批返回 `unknown`），以及空匹配集合（gRPC `Unavailable` 且无结果 trailer，客户端返回 `downlink.ErrUnavailable`）与全部网关返回 `empty`（有效报告、`OK`）。
  - **期限分配与早失回执边界**：真实默认期限为每批发现快照读取 `1s` + 单网关并发直推 `3s`，Broadcaster 服务端 gRPC 默认超时 `5s`；官方 `Publisher` 客户端解除 Kratos 默认 `2s` 统一限制后按 RPC 方法设置期限——`Broadcast` / `BroadcastWithReport` 默认 `6s`，`Push` 与 `Multicast` / `MulticastWithReport` 保持 `2s`，全部方法均继承调用方更短期限及取消信号。若显式配置较短的服务端/客户端超时，或调用方传入更短期限/提前取消，调用方可能先于下游派发结束而失去有效尾部回执（此时健康网关可能已入队）；任何失回执或结果未知场景均**严禁自动重发**。
- **独立随包核对入口（`--downlink-discovery`）与受控演示边界**：
  - 新增独立入口 `./roomdemo/janus-room --downlink-discovery`（完整保留 R75 `./roomdemo/janus-room --downlink` 静态三标记入口不变；两模式均仅接受各自规范单开关，拒绝重复、混用及 `=` 赋值变体）。
  - 复用 Janus 正式回环拓扑：`gw1 = A`（同域不同 UID 的真实加密 TCP + WS 原生帧 + KCP 单 smux 流）、`gw2 = B`（真实 TCP）、错色与错服（同 Zone 不同 SID）两个对照端以及未监听端口 `D`。
  - `janus-room --downlink-discovery` 单次调用同目录兄弟命令 `./roomdemo/roma-broadcast --downlink-discovery <A> <B> <D>`（严格三个独立且互不相同的 `127.0.0.1:<canonical_port>` 参数，仅代表外部注册事件数据而非投递清单；拒绝缺参、多参、重复、非回环、非规范端口、逗号拼接、混参及 `=` 赋值参数）。
  - 在单个存活的 `roma-broadcast` 进程内运行真实 `Publisher → Broadcaster → GateDispatcher`，仅用内存原始 `Get` 记录源替代外部 etcd 注册源（`profile=DEV`、`color=blue`、单服 `SID=1`、26 位大写 `A`/`B`/`C`/`D` boot、节点 `gate-a`/`gate-b`/`gate-c`/`gate-d`、`v0.0.1`、6 键与 6 个 `127.0.0.1` 不同端口端点——2 个 http + grpc + tcp + ws `/ws` + kcp，实际仅拨号 grpc，其余为外部注册元数据；正式配置支持不同端口，环回仅限演示并保留既有 IPv4 解析器）。
  - 连续发起 7 批公开公告（正文依次为 `"发现1"` 至 `"发现7"`，无引号），每批混入合法外色干扰记录（绝不选中），关键批次前刷新 4 秒准入，零业务重试并逐批核对真实回执：① 仅 `A`（`queued`）、② `A + B`（`queued,queued`）、③ 仅 `B`（`queued`）、④ 空集（同时核验 gRPC `Unavailable` 且无结果 trailer，客户端返回 `downlink.ErrUnavailable`）、⑤ `A'`（`C` boot 同 `A` 地址）+ 过时 `D`（`queued,unknown` 且业务失败带完整报告）、⑥ 发现错误（同时核验 gRPC `Unavailable` 且无结果 trailer，客户端返回 `downlink.ErrUnavailable`）、⑦ 仅 `A'`（`queued`）。
  - 正常清理结束后，`roma-broadcast --downlink-discovery` `stdout` 仅输出 `DISCOVERY_SENT\n`（LF）；`janus-room --downlink-discovery` 核对 `A` 的 TCP/WS/KCP 三端各精确按序收到 `发现1, 发现2, 发现5, 发现7`，`B` 收到 `发现2, 发现3`（摘除后零新包），错色与错服（同 Zone 不同 SID）对照端全程零收包且无重发，任一错误、取消或关闭失败不输出成功标记；清理完成后 `stdout` 仅输出 `DOWNLINK_DISCOVERY_OK\n`（LF）。`python3 -B roomdemo/check.py roomdemo` 在默认 `full` 范围保留原 R75 全部正反例并独立新增 R76 成功行、缺兄弟程序与双端坏参/标记泄露反例（`--scope r54|r55` 保持隔离不变）。
- **边界与回退**：本地 `--downlink-discovery` 仅以受控内存 `Get` 源替代外部 etcd 注册中心且将演示目标限制于本机回环（不依赖真实 etcd、外网或 P10），不替代真实生产 etcd 集群发现、租约续期与生产网络回执验收。R76 沿用独立自足 `roomdemo/` 目录交付（不附 `.tar.gz`）。正式环境停用动态发现切回默认 Redis 发布时，必须**先停 Broadcaster 直发（移除 `PANTHEON_BROADCAST_DISCOVERY` 并确认切回 Redis），再停 Janus 接收（移除 `PANTHEON_GATE_BROADCAST_CALLERS`）**；源码回退至 R75 基线为 Janus `645a95c`、Roma `93e8cfa`（Lares `c50ad66`、`api/api-client` `c1092da`、`api/api-server` `efeec52`），本地交付目录异常时另建空目录整体回退至 R75 自足交付目录，切勿混用各版程序。
