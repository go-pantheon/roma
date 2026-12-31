# 订单权益与 PvP 结算

只有 PostgreSQL 中的 `settled` 表示成交。比赛证据、客户端动画、房间快照和投影都不能单独授权发奖。受信后端通过 `app/player/cmd/settle` 调用结算域。命令没有网络监听，每次从标准输入读取一个不超过 1 MiB 的 JSON 对象，拒绝重复键、未知字段和尾随对象。

## 启用

每个环境、颜色使用独立 PostgreSQL 库和 MongoDB 副本集数据库。沿用 Player 配置，设置 `label.profile`、`label.color`、`data.postgresql.source`、`data.postgresql.database`、`data.mongo.source` 和 `data.mongo.database`。PostgreSQL 连接串须指向指定库。Mongo 需支持主节点多数读和多数持久化写。数据库账号、商店密钥、配置文件和命令执行权限仅授予受信服务。禁止透传玩家的 JSON。

先停旧写者并排空，备份并离线核对旧订单和对局。以下步骤适用于全新隔离库。旧表没有登记、摘要和投影回执，不能直接混用。需要保留历史数据时须先另行完成转换和去重验证。回退前隔离所有新写者。

在 Roma 根目录编译，先用建表账号执行一次 `init`，再由进程管理器常驻运行 `worker`。运行账号需要业务表读写权限，无需建库。初始化时 PostgreSQL 绑定环境、颜色和 Mongo 库名，运行时不匹配会拒绝服务。

```sh
go build -o bin/settle ./app/player/cmd/settle
conf=/path/to/isolated-test-config
printf '%s\n' '{}' | bin/settle -conf "$conf" init
printf '%s\n' '{}' | bin/settle -conf "$conf" worker
```

`worker` 启动即扫描，此后每秒触发一轮，上一轮未结束时不会并发启动下一轮。SIGINT 或 SIGTERM 停止。单次补扫可用 `printf '%s\n' '{}' | bin/settle -conf "$conf" recover`。每轮先处理最多 128 笔超期订单，再并发恢复最多 16 场比赛，最后投递最多 128 条记录。整页比赛共用 2 秒上限，且最多占用本轮剩余时间的一半。Mongo 不可用时仍处理订单仲裁和投影，未完成的比赛留待后续轮次。持续检查错误日志、最老未决行的年龄、仲裁和未投递数量。

## 比赛

开局作业完成双方资格校验，绑定对局代、双方、规则、分值和专用对局写权。一个正 `match_id` 只允许登记一次。版本为本次比赛实体的已确认正版本。示例中的身份仅供独立测试。

```sh
terms='{"match_id":7,"generation":2,"player_a":17,"player_b":82,"rule":"zero-sum-v1","points":20,"epoch":1,"boot_id":"test-node","activation_id":"test-match","version":1}'
printf '%s\n' "$terms" | bin/settle -conf "$conf" register
printf '{"winner":17,%s\n' "${terms#\{}" | bin/settle -conf "$conf" settle
printf '%s\n' '{"match_id":7}' | bin/settle -conf "$conf" match
```

1. `register` 先写 PostgreSQL 未决行及唯一证据键，再按 `_id` 建立 Mongo `pvp_evidence` 文档。只有登记命令成功且返回 `pending` 才可开局。查单看到未决行不能代替开局确认。同键改变任一条件都会冲突。
2. 权威比赛进程调用 `settle`，原样提交登记条件并显式指定 `winner`。只能是参赛者之一或 0，0 表示平局。按键、完整写权、版本、登记条件和未关闭状态一次写入胜者和摘要，版本加一并永久关闭。随后锁定 PostgreSQL 登记行，检查撤销及全部条件，按 `zero-sum-v1` 计算一增一减或双方零分，同事务写结果与两条发件箱记录。相同结果重试返回原结果。
3. 撤销用 `printf '%s\n' '{"match_id":7,"generation":2}' | bin/settle -conf "$conf" cancel`。先成交则返回原结果。先撤销则 PostgreSQL 进入 `revoking` 并立即阻断入账，Mongo 按同一键关闭尚未封存的文档或补建墓碑，保留已有证据。撤销期间 `settle` 返回 `pending`，可用 `match` 查单。Mongo 多数确认且 PostgreSQL 完成撤销后才返回 `cancelled`。旧主即使已通过前置读取，也无法在撤销完成后首次封存。进程中断由后台接续。
4. 本域锁定专用对局代，不能直接转让给另一进程，不跟随 Player 或 Room 换主。原主退出时，调度方先按原键撤销并查明终态。已成交沿用原结果，已撤销才允许按业务规则另开新局。禁止把同场滞留结果换代重发。

## 订单

订单来源须先核对已认证主体、商店、交易号和商品归属，并保留可以同键对账的原单。调用方不得根据客户端自报 UID 登记。商店名为 `AppleAppStore` 或 `GooglePlay`，交易号与商店共同唯一。

| 命令 | JSON 字段 | 作用 |
| --- | --- | --- |
| `authorize` | uid、store、transaction、product | 根据可信订单登记固定用户与商品，读取当前状态 |
| `purchase` | 上述字段加 receipt | 生产配置下按商品表和指定交易验票，原子确认权益、摘要与发件箱；启用 `PANTHEON_PAYMENT_DELIVERY=1` 时同事务冻结写入 `payment_deliveries` 并向 `player_timers` 写入 `payment_delivery_wakeup` 唤醒任务（不回填历史旧单） |
| `order` | uid、store、transaction | 查询登记状态 |
| `entitlement` | uid、store、transaction | 核对权益归属及原单摘要，读取原价格和奖品，无需当前商品表 |
| `cancel-order` | 与 authorize 相同 | 仅撤销未决订单，已成交返回 settled，原权益不变 |
| `delivery-status` | uid（可选成对 store、transaction） | 在单一只读快照内仅以 `SELECT` 诊断队首与指定单的阻塞、版本（`state_version`）、原因（`block_reason`）、摘要与兑现证明状态，不依赖交付开关、不连 Mongo、不做任何写入 |
| `delivery-recover` | uid、store、transaction、action、expected_version（block/quarantine 须带 reason；release 可选 schedule_wakeup） | 对既有 `payment_deliveries` 行执行带版本条件的 `block`/`quarantine`/`release` 软状态转换（`release` 须经目录只读校验确认 `FrozenOK && PrizeStatus == ok` 并可选同事务写入唤醒任务），严禁改写 `delivered`、伪造 `Ack` 或回填历史旧单 |

`product` 是服务端商品表的正整数 ID。`gamedata.Load` 启动加载时在重复 ID 校验后对每条 `RechargeProduct` 执行静态预检（要求 `ID > 0`、`ProductID` 与 `Price` 均在 `1..MaxInt64` 范围内以对齐运行期 `VerifyRecharge`、`Prize` 非空、每项道具 `ID > 0` 且在 `ResourceItem` 中存在、数量非零且不超过 `min(MaxInt64, item.Max())`），防止越界商品与新毒单入库；不同内部 `ID` 仍可共享同一 `ProductID`（SKU），历史已冻结订单仍原样保留，不自动改写或跳单。Apple 票据可包含多笔交易，只确认指定的一笔，刷新票据外壳不改变已验证的交易身份。Google 传入含签名购买信息的 JSON 字符串。票据通过受控管道传入，禁止写入日志、命令行和环境变量。商店验票前中断由可信订单源同键对账。已核验新成交订单的背包自动兑现由 `PANTHEON_PAYMENT_DELIVERY=1` 显式开启并经玩家单键 Worker 与不可变持久化证明完成（详述见 [architecture.md](architecture.md#结算自动兑现r51)）；本域仍未接入退款、外部钱包或真实支付渠道。

### 在线自动发货冗余查询治理（R72）

- **激活内已确认回执记忆**：当不可变 `DeliveryReceipt` 在当前激活内经 PostgreSQL 精确确认后，Player 仅在内存中保存该回执的完整深拷贝（不写入 MongoDB 或传输协议）。普通业务保存保留该记忆；重载、换主接管及 CAS 提交新订单证明时自动清空；`Ack` 结果未知且重读未确认或证明冲突时不记录。
- **空闲周期轻量 `EXISTS` 探测与冲突复核**：保留既有 `settlement.DeliveryStore` 接口不变，通过可选接口 `settlement.PendingProbe`（`HasPending(ctx, uid)`）复用 `payment_deliveries_pending(scope,uid,seq) WHERE state='pending'` 部分索引。仅在同激活内已记忆确认回执后的在线周期 tick 上，先执行一次轻量 `HasPending` 探测：无待发单时直接结束本轮（零 `Get`、零 `NextPending`、零 `Ack`）；一旦探测到新待发单，**同一轮**先对原 `DeliveryReceipt` 重新 `Get` 对账防冲突，确认无冲突后再调用 `NextPending` 推进，保持原有在线到账时效与单单串行语义。未提供 `PendingProbe` 的实现仍沿用原确认加拉单路径。
- **围栏、恢复与不回填不变式**：登录、重载/换主与刚完成 `Ack` 确认的当轮仍直接查单；每次 PostgreSQL 调用前复核当前激活写权有效（失权返回 `ownership.ErrFenced` 且不再发请求）；历史未入队旧单不回填，毒单与满仓单继续阻塞队首原样保留。

### 支付异常订单只读诊断（R59）

运行 `settle delivery-status` 仅需独立的最小只读权限账号（对 `settlement_scope` 与 `payment_deliveries` 具备 `SELECT` 及对应 schema 的 `USAGE` 权限，无需 `UPDATE`/`INSERT`/`DELETE`/DDL 权限），不依赖 `PANTHEON_PAYMENT_DELIVERY` 开关、不调用 `OpenDelivery` 或 `init`、不连接 MongoDB，也不推断玩家当前背包容量。

```sh
printf '%s\n' '{"uid":42}' | bin/settle -conf "$conf" -gamedata gen/gamedata/json delivery-status
printf '%s\n' '{"uid":42,"store":"AppleAppStore","transaction":"tx-1"}' | bin/settle -conf "$conf" -gamedata gen/gamedata/json delivery-status
```

- 在单一 `REPEATABLE READ READ ONLY` 事务中先校验 `settlement_scope` 一致性，再读取同 `uid` 的 `pending_count`、最早 `pending` 队首与可选指定单（按 `scope` 与 `uid` 严格隔离，跨 `uid` 返回 `not_found`）；队首损坏或为毒单时不遮挡后单或已兑现单查询。
- 明确区分无记录（`not_found`）、待发（`pending` / 目录缺失或损坏时的 `pending_catalog_unknown`）、毒单阻塞（`blocked_prize`）、被队首阻挡（`blocked_behind_head`）、行/摘要损坏（`corrupt_row`）、已确认有效证明（`delivered`，含 `proof_version`/`proof_epoch`，且不被现行目录变更或目录缺失否定）与证明冲突（`proof_conflict`）。
- 输出 JSON 仅含脱敏诊断字段，不打印原交易号、`scope`、`boot_id`、`activation_id`、DSN 或原始数据库错误；绝不执行 `Ack`、跳单或修库。

### `purchase` 坏表错误分类与异常订单纯只读人工核对步骤（R62）

- **`purchase` 配置表加载分类（`stage=catalog_load`）**：`settle purchase` 在完成订单状态检查（`not found`、`conflict`、`cancelled`、`arbitration` 优先）与支付域初始化后加载 `-gamedata`；目录缺失、空目录、坏 JSON、重复 ID、空奖品或越界 `Price`/`ProductID` 均在局部静默日志与恢复中收敛为精确单行 `settle startup failed stage=catalog_load`（退出码 `1`、`stdout` 为空、零路径/DSN/表内容/panic 堆栈或连接池关闭日志泄露），明确区分于 PostgreSQL 建池故障（`stage=dependency_init`）与未预期程序异常（`stage=startup_panic`）。此时不执行任何写入，订单保持原状态不变（仅原 `pending` 订单仍维持 `pending`，已成交订单仍维持 `settled`），`orders`、`settlement_outbox` 与 `payment_deliveries` 零新增；`delivery-status` 仍沿用缺/坏表降级（`catalog_checked=false`）。
- **三项只读查询的真实最小权限**（均只需对应 schema 的 `USAGE` 与 `settlement_scope` 的 `SELECT`，零写入、零 DDL）：

| 只读命令 | 必需 PostgreSQL `SELECT` 表 | 说明 |
| --- | --- | --- |
| `settle delivery-status` | `settlement_scope`、`payment_deliveries` | 绕过 `PANTHEON_PAYMENT_DELIVERY` 开关校验，不连 Mongo；缺/坏 `-gamedata` 降级标 `catalog_checked=false` |
| `settle order` | `settlement_scope`、`payment_intents` | 查订单登记状态（`pending`/`settled`/`cancelled`/`arbitration`）；不连 Mongo、不加载 `-gamedata`（校验 `PANTHEON_PAYMENT_DELIVERY` 格式） |
| `settle entitlement` | `settlement_scope`、`orders`、`payment_intents` | 仅对已成交订单内部校验归属与原单摘要并返回 JSON `product_id`/`cents`/`prize`（不返回摘要值），无需当前商品表；不连 Mongo（校验 `PANTHEON_PAYMENT_DELIVERY` 格式） |

- **纯只读人工核对步骤**（全程仅用只读账号，不推断玩家背包容量，**不执行停写或排空，严禁跳单、自动或手工假 `Ack`、盲目重试或直接改库**）：
  1. **查队首阻塞概览**：执行 `printf '%s\n' '{"uid":<uid>}' | bin/settle -conf "$conf" -gamedata "$gamedata" delivery-status`，记录 `catalog_checked`、`pending_count` 及 `head` 的 `seq`、`status`、`prize_status`、`frozen_ok` 与 `blocked`。
  2. **按原键查队首与目标单**：对队首单与受阻/待核对目标单分别执行 `printf '%s\n' '{"uid":<uid>,"store":"<store>","transaction":"<tx>"}' | bin/settle -conf "$conf" -gamedata "$gamedata" delivery-status`，区分：
     - `frozen_ok`：冻结字段、原始 `prize` JSON 与库内摘要是否一致（`false` 时待发单判 `corrupt_row`，已兑现单判 `proof_conflict`）。
     - `proof_valid`：仅对已兑现单核验持久化证明（须同时满足 `frozen_ok=true`、`delivered_at`、`proof_version > 0`、`proof_epoch > 0` 与非空 `proof_boot_id`/`proof_activation_id`）；有效已兑现单返回 `status="delivered"` 与 `proof_version`/`proof_epoch`，**不被现行商品/道具目录变化否定**。
     - 阻塞分类：`blocked_prize`（毒单/越界奖品阻塞队首）、`blocked_behind_head`（合法后单被 `head_seq` 阻塞）、`pending_catalog_unknown`（目录缺失或损坏导致未核验现行道具上限）、`corrupt_row`、`proof_conflict`、`not_found`。
  3. **核对订单登记态**：执行 `printf '%s\n' '{"uid":<uid>,"store":"<store>","transaction":"<tx>"}' | bin/settle -conf "$conf" order`，确认原键在 `payment_intents` 中的 `state`（`pending`/`settled`/`cancelled`/`arbitration`）。
  4. **核对已成交冻结权益**：当 `order` 为 `settled` 时，执行 `printf '%s\n' '{"uid":<uid>,"store":"<store>","transaction":"<tx>"}' | bin/settle -conf "$conf" entitlement`（命令内部校验原单归属与摘要，不输出摘要值），核对返回的 JSON `product_id`、`cents`、`prize` 并与可信外部订单源交叉对账。
  5. **停手条件**：一旦命中 `corrupt_row`、`proof_conflict`、`blocked_prize`、`arbitration`，或 `catalog_checked=false` 无法核验现行表，或上游返回未知结果时，**立即停止自动推进与人工补单**，留存原始行与只读核对记录；纯只读核对本身不执行停写或排空，如需停写、排空、隔离或数据处置，另走运维变更审批流程；绝不跳单、绝不伪造或手工 `Ack`、绝不盲目重试或直接修改数据库。

## 未知结果和恢复

退出码非零、超时或响应丢失时保留原业务键，通过 `match` 或 `order` 查证。不得推定失败、改键补发或用投影判断成交。部分命令返回当前状态，必须同时核对 JSON 的 `state`。封存后即使无人重访，后台也会从 PostgreSQL 发现未决行，按已知证据键读取 Mongo 主节点多数确认的结果。无跨键扫描或跨库事务。

从登记起满 24 小时，扫描仍未看到证据的比赛以及未确认的订单转 `arbitration`，保留原行供人工核对。读取故障不能证明缺少证据。仲裁状态禁止自动入账。超期与成交以 PostgreSQL 行上的先后顺序为准。

投影按 `(source,business_id,uid)` 永久保存 `settlement_receipts`，权益明细不带票据。仅新回执在同一条 SQL 中累加 `settlement_projection` 的积分与累计支付金额（分），随后单独确认发件箱。重投不会重复入账。禁止清除回执后重放。外部消费者如需再次兑现，必须在其自身存储中把去重与兑现原子提交。

## 验证

只检查 PostgreSQL 侧的迟到结果、重复提交和并发投影时，可以从工作区父目录执行以下命令。需要非 root 用户，PATH 中有 PostgreSQL 19 的 `initdb`、`pg_ctl` 和 `postgres`。测试在 /tmp 新建私有目录和实例，只监听目录内的 Unix 套接字，退出时清理。无需提供外部连接地址。此范围从已知结果进入 SQL 确认，不验证 MongoDB 封存。

```sh
go -C roma test -tags=localpostgres -race -count=1 -run '^TestLateResultAndDuplicateProjection$' ./pkg/settlement
go -C roma test -tags=localpostgres -race -count=1 ./app/player/cmd/settle
```

### 跨库联调

在工作区父目录加载约定 Go 环境后运行下列命令。lab 提供独立 PostgreSQL 和三节点 Mongo 副本集，测试使用 `D2_POSTGRES_DSN`（指向 `/postgres`，具有创建和删除自建库权限）和 `D2_MONGO_URI`，无需 `D2_ETCD_ENDPOINT`。每个测试及存储基准单独创建随机库并清理，缺少配置直接失败。禁止指向共享服务。

```sh
go -C roma test -race -count=1 ./pkg/settlement ./app/player/cmd/settle
python3 -B verification/ownership/lab/run.py -- go -C roma test -tags=integration -race -count=1 -timeout=120s ./pkg/settlement ./app/player/cmd/settle
python3 -B verification/ownership/lab/run.py -- go -C roma test -tags=integration -run '^$' -bench=. -benchmem -benchtime=100x ./pkg/settlement
```

集成测试用行锁把真实命令停在封存和成交之间，确认封存后杀进程，单独启动 worker，核对原始行、积分、回执及重投结果。另测撤销与重试竞速、旧凭据首次封存、撤销中断、交易回滚和超期仲裁。支付成功路径从商店验票后的 OrderRepo 边界注入测试订单，未验证真实商店账户。
