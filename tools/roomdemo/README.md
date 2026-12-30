# Go Pantheon · 本地演示与开发服务客户端

预编译包适用于 macOS Apple Silicon，需 Python 3.9 或以上版本。十二种本地模式（默认双人房间模式与十一种显式本地模式：`--player`、`--player-idle`、`--inventory`、`--admin`、`--unlock`、`--broadcast`、`--guild`、`--guild-health`、`--mercury`、`--sid`、`--multi-sid`）只使用本机回环端口，无需联网、Go、Git、数据库、证书文件或项目源码。`--inspect` 和 `--service` 都会登录开发服务，只有 `--service` 会发起房间业务写入。

附带 [Janus 注册配置检查器](SERVICES.md#自定义网关部署)、Roma/Lares 多地址 etcd 注册预检入口（见 [多地址 etcd 注册配置](SERVICES.md#多地址-etcd-注册配置)）、离线多服务配置生成与脱敏预览入口（见 [离线多服务配置生成与校验](#离线多服务配置生成与校验)）、双不可变 Secret 部署配置自检入口（见 [双不可变 Secret 部署配置自检](#双不可变-secret-部署配置自检)）、Lares Account 受控安全模板与使用说明（见 [Lares Account 配置模板与端口对齐](#lares-account-配置模板与端口对齐)）、新结算订单自动兑现离线核对入口（见 [结算订单自动兑现配置](SERVICES.md#结算订单自动兑现配置)）、双网关全服公开广播直连下行核对入口（见 [全服公开广播直连网关下行配置](SERVICES.md#全服公开广播直连网关下行配置)、[网关直连广播多传输接入（TCP/WS/KCP）与三标记核对（R75）](SERVICES.md#网关直连广播多传输接入tcpwskcp与三标记核对r75) 与 [全服公开广播动态网关发现（R76）](SERVICES.md#全服公开广播动态网关发现r76)）、公会独立域同宿本地核对入口（见 [公会独立域与 Room 同宿部署配置](SERVICES.md#公会独立域与-room-同宿部署配置)）、服务端权威选服与错服隔离核对入口（见 [服务端权威选服与错服隔离（R73）](SERVICES.md#服务端权威选服与错服隔离r73)）以及多服隔离与受控跨服只读核对入口（见 [多服隔离与受控跨服只读（R74）](SERVICES.md#多服隔离与受控跨服只读r74)）。

## 运行本地演示

当前交付直接提供独立自足的 `roomdemo/` 目录（不附带 `.tar.gz` 归档，验收时复制到全新空目录即可独立运行）。在该目录的父目录直接执行下列命令（首条命令执行完整本地归并检查）：

```sh
python3 -B roomdemo/check.py roomdemo
./roomdemo/lares-notice
./roomdemo/roma-registry
./roomdemo/lares-registry
./roomdemo/roma-player --routes
./roomdemo/roma-player --check-progression
./roomdemo/roma-player --delivery
./roomdemo/janus-room --help
./roomdemo/janus-room --downlink
./roomdemo/janus-room --downlink-discovery
python3 -B roomdemo/registry/config_bundle.py
python3 -B roomdemo/registry/config_bundle.py --mode default
python3 -B roomdemo/registry/config_bundle.py --mode extended
python3 -B roomdemo/registry/config_check.py
python3 -B roomdemo/registry/registry_demo.py
python3 -B roomdemo/startup/check.py
python3 -B roomdemo/run.py --multi-sid
python3 -B roomdemo/run.py --sid
python3 -B roomdemo/run.py --mercury
python3 -B roomdemo/run.py --guild
python3 -B roomdemo/run.py --guild-health
python3 roomdemo/run.py --inventory
python3 roomdemo/run.py --admin
python3 roomdemo/run.py --admin --verbose
python3 roomdemo/run.py --broadcast
python3 roomdemo/run.py --unlock
python3 roomdemo/run.py --player
python3 roomdemo/run.py --player-idle
python3 roomdemo/run.py
python3 roomdemo/run.py --room 901 --idle
```

本地模式每次运行都从空数据开始，结束后自动退出。只在本机可信的单用户环境中运行。各模式需使用同一份自足 `roomdemo/` 目录中的程序；仅当自行从源码打成 `.tar.gz` 归档时，才需要先在空目录执行 `tar -xzf <archive>.tar.gz` 解压。

## 增减道具和礼包

运行 `python3 roomdemo/run.py --inventory`。首先在独立存档中观察道具 3 的自然恢复。每 10 秒恢复 1 个，起始余额 10 个。一次经过 20 秒，以及第 11 秒或第 19 秒保存后再重载，到第 20 秒都应有 12 个。回拨不会重复发放。满额 100 个后消耗 1 个，第 9 秒仍为 99，第 10 秒恢复至 100。演示只控制事件时间，系统时钟不变。

接着观察另一份存档的登录回包。初始有 10 个道具 3，第 21 秒重连首包有 12 个，同秒再登录和第 22 秒仍为 12 个。第 30 秒有 13 个，重新加载后仍为 13 个。每次释放后都会直接核对存档余额和上次恢复时间。登录调用正式库存恢复，不必等待秒级回调。

登录回包内的旧字段 `User.room.room_id` 不能表达多个房间。值为 0 也不能证明未入房。请按已知房号重读 Room 详情。

随后，本机程序在开发模式下调用玩家的四条库存命令。道具 1 和礼包 1 独立计数。增加 101 个礼包时，实际余额为上限 100。继续增加保持 100。扣完礼包后，同号道具仍为 7。再次加到 99 后追加 2，也只到 100。

数量为零或余额不足时应显示“拒绝”。扣礼包不会开奖。程序释放写权后从同一内存仓重载，最终道具余额为 4，礼包余额为 97。该入口仅使用包内数据，不开放管理端发放。

同一入口还会在两个独立内存仓执行开发命令 `Generate Admin Player`。新玩家补齐角色。旧档样例保留 2 级角色、技能、装备和较高的原余额，并模拟退出通知失败。看到“请重新登录核对”时，应重读存档。两组都消费 3 份道具 1，重载后再执行，余额仍为 99999997，存档版本不再增加。

这条命令按存档只执行一次。旧档没有标记，无法判断历史发放，首次执行只补足当前缺额。道具 1、2 的目标各为一亿，道具 3 按上限补到 100。旧版本不识别标记，回退服务后请停用该命令。此功能只供开发环境使用，管理端 AddItem 仍不开放。

另一个独立存档先存入 7 件道具和 6 个礼包，下一次登录只执行 Clear。再次加载应看到空库存。接下来玩家时间加 30 分钟，模拟充值 99 分。重载应仍有 30 分钟偏移和 0.99 的模拟金额。拒绝负数、非数字和超范围输入后，输入 0 重置时间，最后一次重载偏移为零。这里不创建真实订单，也不调整电脑时钟。

### 组合奖励

`--inventory` 还会用一个空存档依次发放道具 1 × 3、礼包 1 × 2 和两者合并的奖励。三次余额依次是 3 和 0、3 和 2、6 和 4。空奖励、有效道具后跟非法项、有效礼包搭配非目录道具，三种请求都整批拒绝。重载后仍为 6 和 4。演示使用正式库存接口，不创建订单，也不开放管理端写入。英雄升级沿用原有扣料和升级规则，不因此启用升级礼包。

### 打开礼包

礼包 1 命中第三组时，在基础奖励之外独立抽取 20 次，每次都按随机表 1 的原权重选取道具 2、4 或 5，再按道具合并。基础奖励本身包含两次随机抽取。每个礼包的基础与可选组总共最多允许 100 次随机表抽取，超限配置在扣包前拒绝。

在 `--inventory` 的独立存档中，程序先将必得道具 1 放满。开包会被拒绝，礼包不扣除。腾出容量后，再打开 1 个礼包，观察命中组、奖励明细和重载后的状态。三组权重依次为 10、10、980。第一组额外获得道具 1 和 5，第二组额外获得道具 2，第三组使用随机奖励表 1。基础奖励单独计算，随机结果每次可能不同。碎片达到解锁条件时会立即扣料，开包回包列出扣料前的奖励。

## 查看物品配置和库存写入结果

运行 `python3 roomdemo/run.py --admin`（或加 `--verbose` 核对服务端诊断日志）。本机玩家 17 初始获得 1 份道具 1。程序通过进程内正式 Player 管理 gRPC 查询随包物品表（`GetItemList`），再调用 `AddItem` 尝试管理端发放。该发放接口尚未开放，仍返回 `Unimplemented`（不支持发放），重新读取玩家 17 的道具 1 余额仍为 1，原有业务输出保持不变。演示使用内存仓，不连接实际管理端。

### 服务端请求与异常恢复日志摘要

在空目录运行 `python3 roomdemo/run.py --admin --verbose` 时，除服务注册与停服提示外，stderr 应包含两条正式 gRPC 请求摘要日志（`msg="server request"`）：

- `GetItemList` 成功：`level=INFO`、`kind=server`、`component=grpc`、`operation=/player.admin.gamedata.v1.GamedataAdmin/GetItemList`、`code=200`、`latency=<秒>`。
- `AddItem` 拒绝：`level=ERROR`、`kind=server`、`component=grpc`、`operation=/player.admin.storage.v1.StorageAdmin/AddItem`、`code=501`、`latency=<秒>`。

Roma 的请求日志（`msg="server request"`）与异常恢复日志（`msg="panic recovered"`）仅记录 `kind`、`component`、`operation`（已知注册操作全路径或 `unknown`）、`code` 和 `latency`（秒，Roma 字段）摘要；Janus 与 Lares 的异常恢复日志为固定异常诊断，不承诺这两者均带 `latency`。所有入口均不输出 `args`、`reason`、`error`、`stack`、请求参数、业务身份、原始错误、panic 值或堆栈，也不通过关闭日志或隐藏 stderr 实现。原有响应、错误、状态码、SLI 与拦截顺序、准入及排空行为均保持不变。

边界说明：独立包 `--admin --verbose` 仅在本地单进程内复现 Roma Player 管理 gRPC 的正常查询与 `AddItem` 拒绝日志摘要，不在包内附加其他部署服务；同期收敛的 Roma Player HTTP、Roma Room HTTP 与一元 gRPC、Lares 账号管理 gRPC（HTTP 侧沿用既有过滤）、Janus 独立 Push HTTP 与一元 gRPC，以及各入口的异常恢复路径，均由各自源仓的正式中间件测试单独验证。流式接口、框架监听/发现日志、OTel 追踪与外部部署不在本项变更范围内。

### 玩家业务与房间流式失败日志摘要

R45 在 Roma 内部收敛三条业务失败日志路径：Player gate 业务错误（含开包、英雄、成本等）、Player Worker 事件处理错误与失败退出，以及 Room tunnel 请求失败与同链路相邻失败日志。各路径直接在日志源头输出固定消息与模块/操作区分及有限错误类别（`kind`），不依赖事后过滤，不传入可能携带身份的日志上下文，不输出业务 ID（如 `uid`/`oid`）、请求载荷、原始错误原文或堆栈；继续保留原有日志级别、操作区分、客户端回复、错误链、SLI、脏标、保存与重连行为。本项仅限定业务失败路径，不变更 dev 显式协议调试日志与正常运行日志，也不新增产品模式或演示宿主过滤。

可在空目录解包后，使用 Python 3 标准库在独立临时拷贝中仅修改礼包表（`ResourcePack.json` 设为无固定道具且 `Radios` 计数 2）与抽奖表（`ResourceRadio.json` 仅含空组与道具 3 超限 101）后直接运行临时拷贝中的 `roma-player --inventory` 复现运行期开包失败摘要日志（单抽样本已在 R46 启动阶段拦截；只改临时拷贝，勿修改原解包目录）：

```sh
python3 - <<'PY'
import json, pathlib, shutil, subprocess, tempfile

with tempfile.TemporaryDirectory() as tmp:
    copy = pathlib.Path(tmp) / "roomdemo"
    shutil.copytree("roomdemo", copy)
    pack = copy / "catalog" / "ResourcePack.json"
    packs = json.loads(pack.read_text(encoding="utf-8"))
    packs[0].update({"Items": {}, "Radios": {"1": 2}, "GroupItems": [], "GroupRadios": [], "GroupWeight": [1]})
    pack.write_text(json.dumps(packs), encoding="utf-8")
    radio = copy / "catalog" / "ResourceRadio.json"
    radios = json.loads(radio.read_text(encoding="utf-8"))
    radios[0].update({"GroupItems": [{}, {"3": 101}], "GroupWeights": [1, 1]})
    radio.write_text(json.dumps(radios), encoding="utf-8")
    subprocess.run([str(copy / "roma-player"), "--inventory"], check=False)
PY
./roomdemo/roma-player --inventory
```

核对要点：两抽样本下每次开包必为空奖或超限，客户端回复仍为 `ErrUnspecified`；stderr 出现安全错误摘要消息 `use pack failed`，可区分模块与有限类别 `kind`（不承诺 `kind` 的具体枚举值），且不包含 `uid`、底层原始错误文本或堆栈；随后直接运行未修改的原包 `./roomdemo/roma-player --inventory` 应正常通过。

边界与回退说明：包内临时拷贝 `--inventory` 用于复现 Player 开包业务失败日志摘要，其余 Player gate（英雄、成本等）、Worker 事件错误与失败退出、Room tunnel 失败及白名单反例由 Roma 源仓 Go 测试覆盖。若需回退服务端该日志改动，须切换对应的 Roma 服务端版本（如 `0cb8683`）；仅在本地演示本身异常时，另建空目录整体回退至 R45 独立包（`roomdemo-r45-darwin-arm64.tar.gz`），勿混用各版程序。

### Player HTTP 入口收敛与管理路由核对

在空目录运行 `./roomdemo/roma-player --routes`（不带额外参数），程序离线构造正式 Player HTTP 服务并遍历已注册路由，不开启网络监听，也不依赖源码。stdout 精确输出以下 7 行保留的管理路由（`METHOD /path`，按整行字典序排列，无重复）：

```text
GET /admin/gamedata/items/list
GET /admin/orders/list
GET /admin/orders/{store}/{trans_id}
GET /admin/users/list
GET /admin/users/{id}
PATCH /admin/orders/{store}/{trans_id}/ack/update
POST /admin/storage/items/add
```

行为变化与保留范围：R43 移除原挂载在 Player HTTP 上的 5 组共 8 条普通玩家开发动作路由（`POST /user/login`、`POST /user/name/update`、`POST /user/gender/set`、`POST /dev/list`、`POST /dev/execute`、`POST /system/heartbeat`、`POST /storage/use/pack`、`POST /hero/level/upgrade`）。准入就绪后访问这些旧 HTTP 路径会返回 404，未知请求不再触发玩家加载或进入 `ExecuteEvent`。保留上述 7 条管理 HTTP 路由、开发环境限制、内部身份校验以及全部原有 gRPC 写权、Player 隧道、R42 日志摘要与准入排空行为；管理发放 `AddItem` 仍返回 `Unimplemented`（501）。

旧工具影响与边界说明：直接调用上述 8 条 Player dev HTTP 路径的旧脚本或调试工具将不再可用，请改走 Janus 网关与原 Player 隧道（包内 `python3 roomdemo/run.py --player` 可验证经 Janus 的登录、开包与重连，`--admin` / `--admin --verbose` 继续验证管理查表、拒发与日志摘要）。`--routes` 仅离线核对已注册路由集合，不替代源仓对 404、权限与环境约束的测试。如确实需要恢复这些旧路由，须回退相应的 Roma 服务端版本（如 `af156af`），而非演示包——独立演示包不监听这些旧 Player dev HTTP 路径。

### 资源表重复 ID 启动校验

加载随包数据表时，`ResourceItem.json`、`ResourcePack.json` 和 `ResourceRadio.json` 不允许出现重复 ID。无论重复行放在原记录之前还是之后，`roma-player` 的 `--admin`、`--inventory`、`--journey` 以及 `python3 roomdemo/run.py --player` 都会在就绪前以非零状态退出，stderr 诊断定位到对应表名（`ResourceItem`、`ResourcePack` 或 `ResourceRadio`）及重复 ID，且不输出 `READY` 或业务结果。

单条合法记录仍可正常加载（例如只保留一条 `ID=3` 且 `Max=11` 的道具记录）。可在独立临时副本中按下方命令核对重复拒启、合法单条 `Max=11` 管理查询对照和还原原表后的恢复，只改临时副本，勿修改原解包目录。

```sh
trial=$(mktemp -d)
cp -R roomdemo "$trial/"
python3 - "$trial/roomdemo/catalog/ResourceItem.json" <<'PY'
import json, pathlib, sys
p = pathlib.Path(sys.argv[1])
rows = json.loads(p.read_text(encoding="utf-8"))
dup = dict(next(r for r in rows if r["ID"] == 3), Name="Steak Dup", Max=11)
p.write_text(json.dumps([dup] + rows), encoding="utf-8")
PY
"$trial/roomdemo/roma-player" --admin
"$trial/roomdemo/roma-player" --inventory
"$trial/roomdemo/roma-player" --journey
cp roomdemo/catalog/ResourceItem.json "$trial/roomdemo/catalog/"
python3 - "$trial/roomdemo/catalog/ResourceItem.json" <<'PY'
import json, pathlib, sys
p = pathlib.Path(sys.argv[1])
rows = json.loads(p.read_text(encoding="utf-8"))
for r in rows:
    if r["ID"] == 3:
        r["Max"] = 11
p.write_text(json.dumps(rows), encoding="utf-8")
PY
"$trial/roomdemo/roma-player" --admin
cp roomdemo/catalog/ResourceItem.json "$trial/roomdemo/catalog/"
python3 "$trial/roomdemo/run.py" --inventory
```

边界说明：本项仅在配置加载阶段校验 `ResourceItem`、`ResourcePack` 与 `ResourceRadio` 三张资源表的重复 ID，不替代运行期检查，也不涵盖配置热更新。

### 礼包与引用抽奖表启动校验

加载配置完成表关联与重复 ID 校验后，服务会遍历全部礼包并复用抽取静态校验：核对礼包自身分组与权重数量、各引用抽奖表的组数与权重数量，以及基础抽奖加单组可选抽奖总次数不超过 100 次（互斥可选组之间不累加）。仅对礼包实际引用的抽奖表新增此项启动校验，未引用抽奖表不在本次加载阶段额外阻断；运行期抽取保护、固定包、组合奖励、20 次独立抽取后合并及升级不加赠均保持不变。

当 `ResourcePack.json`（如三组仅配 `[10, 10]` 两项权重）或被其引用的 `ResourceRadio.json`（如三组仅配 `[50, 20]` 两项权重）错配时，直接运行 `roma-player --journey`（以及 `roma-player` 的 `--admin`、`--inventory` 和 `python3 roomdemo/run.py --player`）会在就绪前以非零状态退出且不输出 `READY`，stderr 诊断包含对应礼包标识（如 `ResourcePack ID=1`）及 `pack group` 或 `radio 1 group` 原因。可在独立临时副本按下方命令核对两例拒启及还原原表后的恢复，只改临时副本，勿修改原解包目录。

```sh
trial=$(mktemp -d)
cp -R roomdemo "$trial/"
python3 - "$trial/roomdemo/catalog/ResourcePack.json" <<'PY'
import json, pathlib, sys
p = pathlib.Path(sys.argv[1])
rows = json.loads(p.read_text(encoding="utf-8"))
rows[0]["GroupWeight"] = [10, 10]
p.write_text(json.dumps(rows), encoding="utf-8")
PY
"$trial/roomdemo/roma-player" --journey
cp roomdemo/catalog/ResourcePack.json "$trial/roomdemo/catalog/"
python3 - "$trial/roomdemo/catalog/ResourceRadio.json" <<'PY'
import json, pathlib, sys
p = pathlib.Path(sys.argv[1])
rows = json.loads(p.read_text(encoding="utf-8"))
rows[0]["GroupWeights"] = [50, 20]
p.write_text(json.dumps(rows), encoding="utf-8")
PY
"$trial/roomdemo/roma-player" --journey
cp roomdemo/catalog/ResourceRadio.json "$trial/roomdemo/catalog/"
python3 "$trial/roomdemo/run.py" --player
```

还原原表后，`python3 "$trial/roomdemo/run.py" --player` 应正常完成容量不足不扣包、开包、保存与重载核对。边界说明：本项仅在配置加载阶段校验礼包及其实际引用的抽奖表，不涵盖配置热更新。

### 确定无效礼包配置启动校验

在既有结构、引用、100 次抽奖预算及静态下界校验之后，配置加载阶段继续检查全体礼包：无分组时按单一固定分支判断；固定 `Items` 超过单品 `Max` 直接拒绝；有分组时忽略零权重路径，逐个正权重包组独立累加同道具固定量、组固定量及各引用抽奖表所有正权重组共同保证的最小量（防溢出），区分必然空奖与随机可产奖。R46 进一步对每条可达包分支（无组或基础加正权重包组合并）检查无固定道具且总抽数恰为 1 的单抽场景：对应抽奖表的正权重分组中至少须有一个非空且每项均不超过单品 `Max` 的合法结果，忽略零权重分组，不做组合穷举。仅在全部可达包组都确定无效时才拒绝启动；存在合法分支（例如固定道具或单抽正权重选项精确达到单品 `Max` 100）时仍允许启动。本项不进入运行期热路径、不调 RNG、不改 `Draw`，复杂随机仍由 `Draw` 与背包运行期容量检查守卫，并保留 20 次独立抽取合并及升级无赠。

可在独立临时副本中按下方命令核对两例确定无效改表（必然空奖与道具 3 固定量 101 超 `Max` 100）在 `roma-player` 的 `--admin`、`--inventory`、`--journey` 及 `run.py --player` 四个入口就绪前拒启（stderr 分别定位 `ResourcePack ID=1` 与 `prize is empty` 或 `pack prize for item 3 exceeds max 100`，且不进入登录或输出业务成功），以及还原原表后的恢复，只改临时副本，勿修改原解包目录。

```sh
trial=$(mktemp -d)
cp -R roomdemo "$trial/"
python3 - "$trial/roomdemo/catalog/ResourcePack.json" <<'PY'
import json, pathlib, sys
p = pathlib.Path(sys.argv[1])
rows = json.loads(p.read_text(encoding="utf-8"))
rows[0].update({"Items": {}, "Radios": {}, "GroupItems": [], "GroupRadios": [], "GroupWeight": [1]})
p.write_text(json.dumps(rows), encoding="utf-8")
PY
"$trial/roomdemo/roma-player" --admin
"$trial/roomdemo/roma-player" --inventory
"$trial/roomdemo/roma-player" --journey
python3 "$trial/roomdemo/run.py" --player
cp roomdemo/catalog/ResourcePack.json "$trial/roomdemo/catalog/"
python3 - "$trial/roomdemo/catalog/ResourcePack.json" <<'PY'
import json, pathlib, sys
p = pathlib.Path(sys.argv[1])
rows = json.loads(p.read_text(encoding="utf-8"))
rows[0]["Items"] = {"3": 101}
p.write_text(json.dumps(rows), encoding="utf-8")
PY
"$trial/roomdemo/roma-player" --admin
"$trial/roomdemo/roma-player" --inventory
"$trial/roomdemo/roma-player" --journey
python3 "$trial/roomdemo/run.py" --player
cp roomdemo/catalog/ResourcePack.json "$trial/roomdemo/catalog/"
python3 "$trial/roomdemo/run.py" --admin
python3 "$trial/roomdemo/run.py" --inventory
python3 "$trial/roomdemo/run.py" --player
```

另可在独立临时副本中直接用 `roma-player` 核对 R46 单抽拒启、合法 `100` 对照、两抽运行期日志摘要及还原恢复（只改临时副本，勿修改原解包目录）：

```sh
trial=$(mktemp -d)
cp -R roomdemo "$trial/"
python3 - "$trial/roomdemo/catalog" <<'PY'
import json, pathlib, sys
c = pathlib.Path(sys.argv[1])
packs = json.loads((c / "ResourcePack.json").read_text(encoding="utf-8"))
packs[0].update({"Items": {}, "Radios": {"1": 1}, "GroupItems": [], "GroupRadios": [], "GroupWeight": [1]})
(c / "ResourcePack.json").write_text(json.dumps(packs), encoding="utf-8")
radios = json.loads((c / "ResourceRadio.json").read_text(encoding="utf-8"))
radios[0].update({"GroupItems": [{}, {"3": 101}], "GroupWeights": [1, 1]})
(c / "ResourceRadio.json").write_text(json.dumps(radios), encoding="utf-8")
PY
"$trial/roomdemo/roma-player" --admin
python3 - "$trial/roomdemo/catalog/ResourceRadio.json" <<'PY'
import json, pathlib, sys
p = pathlib.Path(sys.argv[1])
radios = json.loads(p.read_text(encoding="utf-8"))
radios[0].update({"GroupItems": [{}, {"3": 100}], "GroupWeights": [1, 1]})
p.write_text(json.dumps(radios), encoding="utf-8")
PY
"$trial/roomdemo/roma-player" --admin
python3 - "$trial/roomdemo/catalog" <<'PY'
import json, pathlib, sys
c = pathlib.Path(sys.argv[1])
packs = json.loads((c / "ResourcePack.json").read_text(encoding="utf-8"))
packs[0]["Radios"] = {"1": 2}
(c / "ResourcePack.json").write_text(json.dumps(packs), encoding="utf-8")
radios = json.loads((c / "ResourceRadio.json").read_text(encoding="utf-8"))
radios[0].update({"GroupItems": [{}, {"3": 101}], "GroupWeights": [1, 1]})
(c / "ResourceRadio.json").write_text(json.dumps(radios), encoding="utf-8")
PY
"$trial/roomdemo/roma-player" --inventory
cp roomdemo/catalog/ResourcePack.json roomdemo/catalog/ResourceRadio.json "$trial/roomdemo/catalog/"
"$trial/roomdemo/roma-player" --inventory
```

核对要点：单抽全无效样本在 `--admin` 就绪前以非零状态退出且 stderr 输出包含 `ResourcePack ID=1` 的加载失败；改为合法 `100` 后 `--admin` 正常通过；改回 `101` 并将 `Radios` 设为 2 后 `--inventory` 复现 `use pack failed` 安全 `kind` 摘要（不含 `uid`、原错或堆栈）与 `ErrUnspecified`；还原两表后 `--inventory` 正常通过。

边界与回退说明：本项仅在配置加载阶段拦截确定无效礼包与全无效单抽礼包，不涵盖配置热更新。若服务端启动因已有配置被新校验拦截，应修正异常礼包配置或回退相应的 Roma 服务端版本（R46 单抽校验回退至 `9097307`，R44 静态下界校验回退至 `da2d279`）；仅在本地演示本身异常时，另建空目录整体回退至 R45 独立包（`roomdemo-r45-darwin-arm64.tar.gz`），勿混用各版程序。

### 升级材料上限可达性离线诊断

在空目录直接运行 `./roomdemo/roma-player --check-progression`（独立离线只读模式，不新增 `run.py` 模式），复用同目录 `catalog` 与正式 `loadCatalog` 配置加载，不启动服务、网络、账号或写入。该命令从新玩家正常积攒视角，按各英雄实际起始等级与 `LevelData` 遍历高于起始等级的目标等级（共享等级表不去重，前级不可达仍报告后级），将各升级费用道具需求与有效单品上限 `Max()`（`0` 视作默认上限，超出 `MaxInt64` 按 `MaxInt64` 截顶）逐项比较，仅在需求大于上限时按英雄、目标等级、道具稳定排序输出提示行（如 `升级材料上限不足 hero=1 from=1 to=2 item=3 need=20 max=19`），末行输出总数 `PROGRESSION WARNINGS <N>`（无提示输出 `PROGRESSION WARNINGS 0`，不附 `OK`）。

适用与退出语义：本诊断不改变加载策略、库存与升级规则，不涉及英雄解锁或升级赠礼，继续保留 `Max=11` 等合法配置经 `--admin` 正常加载。无提示与存在提示均以退出码 `0` 结束；配置坏表、与其他模式/参数混用或 stdout 写入失败均以非零状态退出，且不误报 `PROGRESSION WARNINGS 0`。

可在空目录直接运行原表核对（输出 `PROGRESSION WARNINGS 0`），并在独立临时副本中将道具 3 的 `Max` 改为 `19` 复现 4 条提示（两英雄 1→2 级需求 20、2→3 级需求 50，终行 `PROGRESSION WARNINGS 4`，退出 0；改为 `20` 仅报两英雄 3 级共 2 条，改为 `50` 或 `0` 为 0 条），再还原原表复验 `--check-progression`、`--unlock` 与 `--inventory`（只改临时副本，勿修改原解包目录）：

```sh
./roomdemo/roma-player --check-progression
trial=$(mktemp -d)
cp -R roomdemo "$trial/"
python3 - "$trial/roomdemo/catalog/ResourceItem.json" <<'PY'
import json, pathlib, sys
p = pathlib.Path(sys.argv[1])
rows = json.loads(p.read_text(encoding="utf-8"))
for r in rows:
    if r["ID"] == 3:
        r["Max"] = 19
p.write_text(json.dumps(rows), encoding="utf-8")
PY
"$trial/roomdemo/roma-player" --check-progression
cp roomdemo/catalog/ResourceItem.json "$trial/roomdemo/catalog/"
"$trial/roomdemo/roma-player" --check-progression
"$trial/roomdemo/roma-player" --unlock
"$trial/roomdemo/roma-player" --inventory
```

回退说明：本项仅在 `roma-player` 增加离线只读诊断入口，不影响服务端启动拒载与运行期逻辑；若需移除该离线诊断入口，可回退 Roma 源码至 `d6afe07`；仅在本地演示包本身异常时，另建空目录整体回退至 R46 独立包（`roomdemo-r46-darwin-arm64.tar.gz`），两者不能混用。

### 充值商品表重复 ID 启动校验

加载配置阶段复用既有表校验按 `RechargeProduct.ID` 检查 `RechargeProduct.json` 的列表与映射，拒绝同 `ID` 的完全相同记录、异价正反序或不同 `ProductID`（商店 SKU），在就绪前以非零状态退出并报告 `RechargeProduct duplicate ID=<id>`，同时沿用两层全局状态清空与修复后重载恢复。本项唯一键仅限 `ID`，不同 `ID` 共享相同 `ProductID` 仍可加载；不新增 CLI 模式，不改动生成文件、原表价格与奖励、验票、老档，也不涉及真实资金或支付。

可在独立临时副本中按下方命令直接运行 `roma-player --check-progression` 与 `roma-player --admin`，核对重复 `ID=1` 拒启与还原原表后的恢复（只改临时副本，勿修改原解包目录）：

```sh
trial=$(mktemp -d)
cp -R roomdemo "$trial/"
python3 - "$trial/roomdemo/catalog/RechargeProduct.json" <<'PY'
import json, pathlib, sys
p = pathlib.Path(sys.argv[1])
rows = json.loads(p.read_text(encoding="utf-8"))
dup = dict(next(r for r in rows if r["ID"] == 1), Price=199)
p.write_text(json.dumps([dup] + rows), encoding="utf-8")
PY
"$trial/roomdemo/roma-player" --check-progression
"$trial/roomdemo/roma-player" --admin
cp roomdemo/catalog/RechargeProduct.json "$trial/roomdemo/catalog/"
"$trial/roomdemo/roma-player" --check-progression
"$trial/roomdemo/roma-player" --admin
```

核对要点：坏表时两个入口均在就绪前以非零状态退出，stderr 包含 `RechargeProduct duplicate ID=1`，且不输出 `PROGRESSION WARNINGS 0` 或管理端成功结果；还原 `RechargeProduct.json` 后，`--check-progression` 输出 `PROGRESSION WARNINGS 0`、`--admin` 正常通过。

回退说明：若服务端因既有重复 `RechargeProduct` 配置被拦截，应先修正重复 `ID` 配置，确需回退校验行为须切换 Roma 服务端源码至 `fcabf8c`；仅在本地演示包本身异常时，另建空目录整体回退至 R47 独立包（`roomdemo-r47-darwin-arm64.tar.gz`），两者不能混用。

### 新结算订单自动兑现核对

在空目录解包后直接运行 `./roomdemo/roma-player --delivery`（仅传 `--delivery`，不带其他参数，不新增 `run.py` 模式）。该入口复用生产 `life.Worker` 单键串行回调、正式兑现逻辑、库存容量校验与同快照 CAS 不可变持久化证明，仅以进程内模拟替代外部持久化与已核验支付源，不在测试宿主侧发奖。命令需等待真实 Worker 周期 tick 完成，请预留充足运行时间；全部核对通过时以退出码 `0` 结束，并在 stdout 末尾依次输出唯一且相邻的两行 `DELIVERY_DIAG_OK` 与 `DELIVERY_OK`（允许前置业务输出）；传入多余参数或任一步骤失败均以非零状态退出。

```sh
./roomdemo/roma-player --delivery
```

核对要点与行为契约：

- **复用既有结算域与同期开关**：沿用既有 `app/player/cmd/settle` 的 `init` 显式建表与按 `(label.profile, label.color, data.mongo.database)` 编码的 `settlement_scope`。自动兑现默认关闭（`PANTHEON_PAYMENT_DELIVERY` 未设置或为 `0`），仅设为 `1` 时启用，其他值拒绝启动；`settle` 与 Player 须同期开关。启用时 `settle` 在 `payment_intents → orders + settlement_outbox` 成交同事务另行写入独立待发队列，原样冻结 `store`、`trans_id`、`uid`、`product`、`cents` 与完整 `Prize`（即使已核验新成交的 `Prize` 含零值或异常数量也冻结原值，后续不通过改表自动换奖；随包三档 `RechargeProduct.json` 均为道具 1 正数奖励），仅合法正数库存道具实际可兑现；不回填旧订单，也不改动原有 PvP 结算、`settlement_outbox.delivered` 投影回执与旧订单管理路径。
- **登录后延迟可见与在线周期顺序**：Player 仅在既有 `life.Worker` 单键串行内按真实玩家对象的 UID 限时拉取本用户新单，绝不由外部指定发货。登录时先独立生成登录回包再静默兑现，用户看到的登录返回为本轮兑现之前的状态；在线周期仍保持**每秒查询一次**，兑现置于全部库存恢复与通知之后，避免同轮其他回调泄露未保存余额。兑现仅静默入包、记录待持久化标记并置 `ChangedImmediately`，严格由既有 Worker 随事件异步 checkpoint，本轮不推送、不 ack，也不新增发奖通知或同步 checkpoint；持久化确认后的新库存通过现有正式查询或下次重新登录查看，不改动登录或传输协议。
- **在线空闲轻量探测与同轮对账（R72）**：保持既有 `settlement.DeliveryStore` 接口与每秒查询频率不变，新增可选探测接口 `settlement.PendingProbe`（`HasPending(ctx, uid) (bool, error)`）。仅在同一激活期内存中已有完整深拷贝确认回执且处于在线周期 tick 时，Worker 先执行轻量 `HasPending` 探测（每 5 个空闲 tick 精确 5 次 `HasPending`、零 `Get`/`NextPending`/`Ack` 与零额外存档）；探测临时报错仅记日志不降级失活、也不发冗余读；一旦探测到新待发单，同轮立即重做 `Get` 回执对账，确认无冲突后再调用正式 `NextPending`，冲突时立即清缓存并阻断推进。不实现 `PendingProbe` 的存储沿用原有确认与拉单路径；登录、换主/重载以及刚完成 `Ack` 确认的当轮均直接核对拉单，不跳过。
- **整单预检、满仓与异常单阻塞**：仅合法正数库存道具（正数已配置道具 ID、正数且不超过 `MaxInt64`）实际可兑现，组合先全预检再一次变更；若冻结 `Prize` 含零值、非法道具或异常数量，或任一项满仓溢出，待发整单均不进背包、原样保留待发（不拆单、不截断，也不通过改表自动换奖）。每名玩家按 UID 稳定顺序单单推进：满仓溢出在腾出容量后整单自动重试恢复；含零值或异常数量的待发单会持续阻塞同一玩家的后续待发订单，须停写排空后人工对账处理。
- **不可变持久化证明与未知恢复**：与背包同 token/version CAS 快照持久化成功（或新主重载见到同一证明）后才产生不可变持久化证明（含 `scope`、订单键、完整冻结内容、保存版本与保存时 token），普通保存不改写历史证明；每名玩家同一时刻仅推进一单，确认上一条已持久化证明完成独立幂等 ack 后才能覆盖。`Save` 结果未知时停写并重载核对；PG `Ack` 结果未知时，下一步由 Worker 复验写权有效后再重读 PostgreSQL 核对；换主重载后新主可凭同一历史证明完成未确认单的幂等 ack，失权后禁止发起新请求，换主前已发出的迟到提交仅能按完全匹配条件确认旧主自己已持久化的原单，无法覆盖或确认新单；历史旧档向下兼容，不回填旧单，损坏标记拒绝加载。

边界、迁移与回退说明：本离线入口仅覆盖本地模拟持久化与已核验支付源下的登录/在线周期兑现、延迟可见、重复重载不双发、空闲 5 tick 轻量 `HasPending` 探测（零冗余 `Get`/`NextPending`/`Ack` 与零额外存档）、探测瞬时错误恢复、新单到账同轮 `Get` 对账与冲突阻断、满仓阻塞与恢复、未知回执、旧主迟到 ack/新主接管、只读诊断及历史隔离，不连接真实数据库或真实支付商店，**不接入也不宣称已有真人支付或真实支付渠道验收**；真实 PostgreSQL 事务、`HasPending` 索引查询、状态与 `settlement_scope` 由源仓在临时私有 Unix socket PostgreSQL 中单独验证。正式环境启用、停写迁移与回退要求见 [结算订单自动兑现配置](SERVICES.md#结算订单自动兑现配置) 与 [在线自动发货冗余查询治理（R72）](SERVICES.md#在线自动发货冗余查询治理r72)：启用前须完成 `settle init`、`settlement_scope` 一致性核对并按步骤同步开关；回退前必须先停写并排空在途会话与结算任务、完成待发队列与存档回执对账，**保留待发队列与玩家存档中的历史标记，禁止新旧版本混用**（R72 仅移除在线空闲冗余探测时 Roma 源码回退基线 `6456799`，整体回退自动兑现功能基线 `678b51f`）；若仅本地交付目录异常，另建空目录整体回退至 R71 自足交付目录，勿混用各版程序。

## 写入结果未确认时查原房

保留原配置、原房号、原房间类型和原来的房主与访客账号。使用[下方的服务和凭据准备说明](#用两个已有账号操作开发服务)，跳过分配新房号的步骤。在已设置四个账号环境变量的私有进程中执行以下命令。

```sh
python3 roomdemo/run.py --inspect service.json
```

也可以交互输入原账号。下方命令只查房，凭据只传给子进程。

```sh
python3 - --inspect <<'PY'
import getpass, os, sys
for role, label in (("OWNER", "房主"), ("GUEST", "访客")):
    for field, prompt in (("USER", "用户名"), ("PASSWORD", "密码")):
        os.environ[f"PANTHEON_{role}_{field}"] = getpass.getpass(label + prompt + " > ")
os.execv(sys.executable, [sys.executable, "-I", "roomdemo/run.py", sys.argv[1], "service.json"])
PY
```

两个账号会重新登录 Lares，可能影响已有会话。仅房主连接网关，向原房间发送一次详情查询。不会建房、申请、审批或重试。

- 成功时查看指定访客是否待审、已加入、有邀请或未见相应记录。结果只代表当前可见状态，无法证明先前写入何时落盘。
- 未找到可能表示已关闭，不能据此复用房号。身份或视图受限时显示当前不可见。结果冲突、超时或无法确认时以非零状态退出。保留原房号核对，勿重放写入。

## 用两个已有账号操作开发服务

先阅读[服务清单和配置说明](SERVICES.md)。需要已部署的 Lares、Janus、Roma Player 和 Roma Room、两个独立开发账号、客户端私钥和匹配的服务端证书。包内的 `roma-service` 直接调用 Lares 用户名登录接口，在 Janus 完成加密 TCP 握手后使用 Room 模块。它不会注册账号、进入 Player 角色或启动服务器。正式 Janus 仍需 Player 和 Room 的探测结果都正常才接受握手。

1. 在解压目录的上一级执行 `cp roomdemo/service.example.json service.json`，将地址、密钥和证书路径、区服、颜色、房间类型改为目标开发环境的值。文件相对路径以配置文件所在目录为准。
2. 指定一个**独占且从未使用过**的正整数房号。仅在开发环境操作。房间会保留在服务中，退出不会销毁。查到开放房间时客户端直接退出。已关闭的房间在查询时也显示为未找到，服务端会拒绝随后的一次建房请求，原关闭记录不变。查房和创建是两次请求，请避免其他客户端同时使用该房号。
3. 如已在私有进程环境设置两组凭据，可直接执行 `python3 roomdemo/run.py --service service.json`。如需交互输入，请在上方查房示例中将第一行的 `--inspect` 改成 `--service`，这会写入房间数据。请勿在共享环境保留这些变量。`--service` 单独使用，房号取自配置文件。

完成时双方均已从服务重读同一房间，成员 2 人，待审 0 人。成功只说明本次请求与视图符合预期。登录和网络交换各有 1 秒期限，整个网络流程上限 20 秒。连接中断、超时或未获确认时程序以非零状态退出，不自动重发。请先运行 `--inspect` 核对原房间，不要直接重跑。退回上一版仅影响本地程序，不会撤销服务写入。

## 本地模式详解

### 公告服务准入、日志脱敏与排空

在空目录直接运行 `./roomdemo/lares-notice`（不带参数）。程序在本机临时回环端口启动正式的 Lares Notice HTTP 和 gRPC 服务、业务层与准入门禁，仅注入临时内存仓和模拟健康探测信号，无需 PostgreSQL、Redis 或 etcd。

1. 初始未就绪状态下，`/readyz` 返回 503，HTTP 公告查询（`GET /notices/v1/list`）返回 503，gRPC 管理读（`NoticeAdmin`）返回 `Unavailable`，请求不会穿透到内存仓。
2. 写入健康探测后双入口恢复正常读取；再次模拟探测失败会拒绝两端请求，恢复探测后重新可用。
3. 模拟业务载荷、请求参数及存储层原始错误后，核对服务端捕获日志非空且不包含任何模拟敏感内容或原始错误文本。
4. 通过正式公开 HTTP 接口、实际日志捕获与内存仓依次模拟空表、带合成敏感错误的存储故障和恢复有数据三态：空表与存储失败保持相同兼容响应（HTTP 200、`CODE_SUCCEEDED` 与空列表），并核对每次业务查询仅产生一条准确业务日志（`notice_result=empty` / `store_error` / `available`，故障不误记为正常），通过后输出“公告空表、查询失败与恢复核对通过”。
5. 在 HTTP 与 gRPC 请求均处于在途状态时按本代 ID 触发排空：排空期间 `/readyz` 与两端新请求全部拒绝，延迟或后续健康刷新不能将状态恢复为就绪；放行在途请求并关闭客户端连接后，确认终态为 `drained`。看到 `NOTICE_OK` 且退出码为 0 表示全部核对通过；传入多余参数或任一步骤失败均以非零状态退出。

可观测与兼容说明：公开 HTTP `NoticeList` 保持原有兼容协议不变，正常空表与存储失败均返回 HTTP 200、`CODE_SUCCEEDED` 和空列表，不修改协议、也不允许客户端据此推断故障。正式服务复用既有 `slog` 在每次业务查询输出唯一固定字段 `notice_result`（`empty`、`store_error` 或 DTO 转换完成后的 `available`）：存储失败保持 `ERROR` 级别与原消息 `notice list failed`；正常空表与有数据为 `INFO` 级别（若运行环境日志级别高于 `INFO`，正常业务结果将不可见）。准入拒绝与 panic 恢复不伪报业务结果，不透传原始异常、业务正文或客户端标记；既有 R36 传输日志脱敏白名单、准入、排空与管理接口不变，无新增指标或外部依赖。

边界说明：`lares-notice` 仅在单进程内用内存仓和模拟探测复现正式双入口的准入、可观测、脱敏与排空行为，测试宿主不承担生产逻辑，不连接真实数据库、Redis 或 etcd，也不覆盖实机多节点租约竞争、跨进程控制套接字切换或生产网络隔离。

正式部署 Notice 服务时需同步迁移配置模板：服务名固定为 `lares.notice.interface`（不可与账号服务互替），使用独立健康端口 `/readyz` 并为进程准备独占控制目录 `/run/pantheon/control`（排空等待上限 30 秒），公开 HTTP 仅暴露公告查询、管理 HTTP 仅在 `dev` 环境启用，管理 gRPC 需部署在受信集群网络内。

### 公告表显式初始化与只读校验

发行包附带独立的 `lares-notice-schema` 命令（仅支持 `init` 或 `verify` 单个子命令），用于将公告表 DDL 从服务启动期彻底剥离。命令仅从 stdin 读取单行有界 PostgreSQL DSN（必须显式指定 `dbname`，禁止经命令行参数传递 DSN），输出固定结果且不回显密码、DSN 或底层原始错误；成功退出码为 `0`（不承诺具体成功文本），空 stdin、多行输入、混参/多余参数、缺少 `dbname` 或初始化/校验失败均以非零状态退出。

职责与前提说明：

- **显式初始化（`init`）**：仅 `init` 执行 DDL，在单个事务内加锁创建 `public.notices` 并复验已有表结构；兼容已存在的正确 `public.notices` 表且不破坏旧数据，重复执行幂等；不自动迁移旧表结构、不自动建角色、不自动 `GRANT`，隔离库与权限由运维提前预置。
- **只读校验（`verify`）与运行期无 DDL**：Notice 服务端启动时两个仓储复用同一只读 `verify`，运行期不再执行任何 DDL。`verify` 校验 `public.notices` 的列类型、非空约束、主键、`id` 默认值与实际关联序列，拒绝额外无默认值的必填列，并核验当前角色具备 `public.notices` 的 `SELECT`/`INSERT`/`UPDATE`/`DELETE` 权限及关联序列的 `USAGE` 权限；不要求也不授予 `CREATE` 权限，且 `verify` 不消耗序列值。
- **`public` schema 与历史表前提**：所有 SQL 显式指向 `public.notices`，避免因 `search_path` 不同在切换后静默读空。若历史公告表位于其他 schema，运维须在切换前先迁移至 `public.notices` 并核对数据；若 `public.notices` 已存在但不符合目标结构（如旧版四列表），`init` 与 `verify` 均在事务回滚后拒绝，原表与旧数据原样保留。

如需在干净环境验证（仅依赖本机 PostgreSQL 公共命令行工具 `initdb`、`pg_ctl`、`createdb`、`psql`，使用全新临时目录与私有 Unix socket 并禁用 TCP，无需 Redis，不连接本机任何既有数据库，无敏感数据，结束自动停库并由 Python `TemporaryDirectory` 清理），在解包目录运行：

```sh
python3 - <<'PY'
import pathlib, shutil, subprocess, tempfile

if not shutil.which("initdb"):
    raise SystemExit("未找到 initdb，请先将本机 PostgreSQL bin 目录加入 PATH")

schema_bin = str(pathlib.Path("roomdemo/lares-notice-schema").resolve())

def run(cmd, *, input_text=None, check=True):
    return subprocess.run(cmd, input=input_text, text=True, capture_output=True, check=check)

with tempfile.TemporaryDirectory(dir="/tmp", prefix="notice-pg-") as tmp:
    data_dir = str(pathlib.Path(tmp) / "data")
    log_file = str(pathlib.Path(tmp) / "pg.log")
    run(["initdb", "-D", data_dir, "-U", "postgres", "--auth=trust", "--no-sync"])
    run(["pg_ctl", "-D", data_dir, "-l", log_file,
         "-o", f"-c listen_addresses= -c unix_socket_directories={tmp}", "start"])
    try:
        run(["createdb", "-h", tmp, "-U", "postgres", "notice_demo"])
        run(["createdb", "-h", tmp, "-U", "postgres", "notice_legacy"])

        admin_dsn = f"host={tmp} dbname=notice_demo user=postgres sslmode=disable\n"
        app_dsn = f"host={tmp} dbname=notice_demo user=notice_app sslmode=disable\n"
        legacy_dsn = f"host={tmp} dbname=notice_legacy user=postgres sslmode=disable\n"

        # 1. 缺表时 verify 拒绝
        assert run([schema_bin, "verify"], input_text=admin_dsn, check=False).returncode != 0

        # 2. 显式 init 建表、写入数据并重复 init（兼容不破坏旧数据）
        run([schema_bin, "init"], input_text=admin_dsn)
        run(["psql", "-X", "-q", "-h", tmp, "-U", "postgres", "-d", "notice_demo", "-v", "ON_ERROR_STOP=1", "-c",
             "INSERT INTO public.notices (title, content, start_time, end_time) "
             "VALUES ('existing', 'keep', NOW(), NOW() + INTERVAL '1 hour');"])
        run([schema_bin, "init"], input_text=admin_dsn)
        kept = run(["psql", "-X", "-q", "-h", tmp, "-U", "postgres", "-d", "notice_demo", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-c",
                    "SELECT count(*) FROM public.notices WHERE title = 'existing';"]).stdout.strip()
        assert kept == "1", kept

        # 3. 错误旧表拒绝且原样保留
        run(["psql", "-X", "-q", "-h", tmp, "-U", "postgres", "-d", "notice_legacy", "-v", "ON_ERROR_STOP=1", "-c",
             "CREATE TABLE public.notices (id BIGINT PRIMARY KEY, title TEXT NOT NULL, content TEXT NOT NULL, created_at TIMESTAMPTZ NOT NULL);"
             "INSERT INTO public.notices VALUES (1, 'legacy', 'data', NOW());"])
        assert run([schema_bin, "init"], input_text=legacy_dsn, check=False).returncode != 0
        assert run([schema_bin, "verify"], input_text=legacy_dsn, check=False).returncode != 0
        legacy_kept = run(["psql", "-X", "-q", "-h", tmp, "-U", "postgres", "-d", "notice_legacy", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-c",
                           "SELECT count(*) FROM public.notices WHERE id = 1;"]).stdout.strip()
        assert legacy_kept == "1", legacy_kept

        # 4. 运维预置受限运行角色（表 CRUD + 序列 USAGE，禁止 CREATE）
        run(["psql", "-X", "-q", "-h", tmp, "-U", "postgres", "-d", "notice_demo", "-v", "ON_ERROR_STOP=1"],
            input_text=(
                "REVOKE CREATE ON SCHEMA public FROM PUBLIC;\n"
                "CREATE ROLE notice_app LOGIN;\n"
                "GRANT CONNECT ON DATABASE notice_demo TO notice_app;\n"
                "GRANT USAGE ON SCHEMA public TO notice_app;\n"
                "GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.notices TO notice_app;\n"
                "DO $$ DECLARE seq text := pg_get_serial_sequence('public.notices', 'id');"
                " BEGIN EXECUTE format('GRANT USAGE ON SEQUENCE %s TO notice_app', seq); END $$;\n"
            ))

        # 5. 受限角色 verify 成功且不消耗序列，真实读写成功，CREATE 被拒
        seq_name = run(["psql", "-X", "-q", "-h", tmp, "-U", "postgres", "-d", "notice_demo", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-c",
                        "SELECT pg_get_serial_sequence('public.notices', 'id');"]).stdout.strip()
        seq_before = run(["psql", "-X", "-q", "-h", tmp, "-U", "postgres", "-d", "notice_demo", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-c",
                          f"SELECT last_value, is_called FROM {seq_name};"]).stdout.strip()
        run([schema_bin, "verify"], input_text=app_dsn)
        seq_after = run(["psql", "-X", "-q", "-h", tmp, "-U", "postgres", "-d", "notice_demo", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-c",
                         f"SELECT last_value, is_called FROM {seq_name};"]).stdout.strip()
        assert seq_before == seq_after, (seq_before, seq_after)

        new_id = run(["psql", "-X", "-q", "-h", tmp, "-U", "notice_app", "-d", "notice_demo", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-c",
                      "INSERT INTO public.notices (title, content, start_time, end_time) "
                      "VALUES ('app', 'rw', NOW(), NOW() + INTERVAL '1 hour') RETURNING id;"]).stdout.strip()
        assert new_id.isdigit(), new_id
        run(["psql", "-X", "-q", "-h", tmp, "-U", "notice_app", "-d", "notice_demo", "-v", "ON_ERROR_STOP=1", "-c",
             f"SELECT title FROM public.notices WHERE id = {new_id};"
             f"UPDATE public.notices SET title = 'app-updated' WHERE id = {new_id};"
             f"DELETE FROM public.notices WHERE id = {new_id};"])
        assert run(["psql", "-X", "-q", "-h", tmp, "-U", "notice_app", "-d", "notice_demo", "-v", "ON_ERROR_STOP=1", "-c",
                    "CREATE TABLE public.should_fail(id int);"], check=False).returncode != 0
        print("NOTICE_SCHEMA_PG_PLAYBACK_OK")
    finally:
        run(["pg_ctl", "-D", data_dir, "-m", "fast", "stop"], check=False)
PY
```

恢复与回退说明：初始化失败时事务回滚；若 `init` 提交状态未知，先运行只读 `verify` 确认表结构与权限，切勿删表。回退至旧版 Notice 服务端前须先恢复旧版依赖的数据库权限前提，**严禁删除 `public.notices`**。若仅本地演示包异常，另建空目录整体回退至 R48 独立包（`roomdemo-r48-darwin-arm64.tar.gz`），勿混用各版程序。

### 多地址 etcd 注册与预检核对

R50 将多地址 etcd 注册扩展至同一受信、地址全寿命稳定的 etcd 集群，覆盖 Roma（Player / Room / Broadcaster）、Lares（Account / Notice）及共用控制器，同时保留 Janus 既有 `PANTHEON_GATE_CLUSTER_ID` 与离线配置检查器（见 [SERVICES.md](SERVICES.md#自定义网关部署)）。不扩副本、不切流，也不自动创建集群。

- **配置与校验规则**：五个服务沿用各自现有 YAML `etcd.endpoints` 数组（1–16 个去重地址），未设置 `PANTHEON_ETCD_CLUSTER_ID` 时保留旧单地址兼容；多地址部署必须显式设置无前导零正十进制 `uint64` 的 `PANTHEON_ETCD_CLUSTER_ID`（显式设为空值同样拒绝，与 Janus 的 `PANTHEON_GATE_CLUSTER_ID` 保持同值；显式设置该 ID 时含单地址在内均遵循与 Janus 一致的 `host:port` 语法限制）。启动时在首次 `Grant` 与注册前对全部端点执行有界 `Status` 同集群核验（Roma 覆盖 `ownership.StartForSlot` 的 boot 与注册两套租约），校验 `Grant`、`Txn`、续约与退出响应及端点不漂移；运行期同集群失单点由原生客户端沿剩余固定端点切换、不盲目重放、失权即拒。
- **空目录无参核对**：在空目录解包后直接运行下列无参命令：

```sh
./roomdemo/roma-registry
./roomdemo/lares-registry
python3 -B roomdemo/registry/registry_demo.py
```

核对要点：`./roomdemo/roma-registry` 退出码为 `0` 且输出单独一行 `ROMA_REGISTRY_OK`；`./roomdemo/lares-registry` 退出码为 `0` 且输出单独一行 `LARES_REGISTRY_OK`；`python3 -B roomdemo/registry/registry_demo.py` 退出码为 `0`，在末行 `REGISTRY_OK` 之前输出单独一行 `MULTI_ENDPOINTS_OK`。既有 `./roomdemo/janus-registration` 示例继续按 [自定义网关部署](SERVICES.md#自定义网关部署) 复验。

边界与回退说明：`roma-registry` 与 `lares-registry` 仅在本地以回环模拟替代外部 etcd 后端，配置解析、预检与切换判断均由正式入口及原生客户端执行，测试宿主不代做切换判断；独立包演示不构成外部多节点 etcd 集群或生产环境实测结论。如需对接真实本机临时 `etcd` 进程人工复验，须按 [多地址 etcd 注册配置](SERVICES.md#多地址-etcd-注册配置) 准备同集群固定端点列表与 `PANTHEON_ETCD_CLUSTER_ID`。从多地址回退至旧单地址前，须先排空在途请求、完成业务对账，并确认旧租约与 `pending` 清理记录全部结清；如需回退服务端代码，须切换对应版本（Roma `6c76a2e`、Lares `61623e8`）；仅本地演示包本身异常时，另建空目录整体回退至 R49 独立包（`roomdemo-r49-darwin-arm64.tar.gz`），勿混用各版程序。

### 离线多服务配置生成与校验

在空目录解压后执行 `python3 -B roomdemo/registry/config_bundle.py`（纯 Python 3.9+ 标准库与随包 `roomdemo/registry/` 精确依赖，无需 `kubectl`、`openssl`、联网或源码目录；请勿使用屏蔽同目录导入的 `-I`）。

```sh
python3 -B roomdemo/registry/config_bundle.py
python3 -B roomdemo/registry/config_bundle.py --mode default
python3 -B roomdemo/registry/config_bundle.py --mode extended
```

能力与边界说明：

1. **一个正式生成器、一个 CLI、两种配置模式**：`roomdemo/registry/config_bundle.py` 提供正式 Python 生成与校验 API（接收调用方显式提供的真实完整输入）及独立离线 CLI。默认四服务模式（`--mode default`）复用 `apps.resources`；显式扩展六服务模式（`--mode extended`，限定 `sim/smoke` 拓扑，增含 `notice` 与 `broadcaster`）复用配置构造逻辑，输出纯配置文件、环境变量清单、秘密引用与初始化说明，不生成带无效启动器的 Deployment。
2. **跨侧契约与正式注册校验**：扩展模式绑定 R50 多地址/同群 etcd ID、R49 Notice 显式初始化前提、R51/R66 配对 `settle`（含 `worker` 与独立 `purchase` 购买方声明）与 Player 自动兑现开关、R52 Broadcaster 与 Janus 双侧名单、R53 公会独立专用 MongoDB 与 UUID，以及 R67 默认/多实例/扩展配置下 Room 精确参数 `-conf /conf` 且无游戏表依赖（Player 与 `settle` 保留游戏表依赖）；将实际生成物转换为只读 Pod/Secret 视图送入正式 `registration._pods` 并补充校验全部跨侧契约。无参运行时执行合成自检与必验反例（错群、缺端点、旧 `items` 挂载、Notice 未初始化、支付单侧开启或漏配购买方、广播名单错配、公会缺专库或 UUID、Room 残留 `-gamedata` 参数、秘密泄露），全部通过退出码 `0` 且末行输出单独一行 `BUNDLE_OK`。
3. **无明文泄露与保留既有入口**：`--mode default` 与 `--mode extended` 仅向 stdout 打印脱敏预览，不提供 `--out` 也不写出含密文件；R54 `config_check.py`（`CONFIG_OK`）与 `registry_demo.py`（`REGISTRY_OK`）及默认执行路径均原样保留。如需回退，另建空目录整体回退至 R54 独立包（`roomdemo-r54-darwin-arm64.tar.gz`），勿混用各版程序。

### 双不可变 Secret 部署配置自检

在空目录解压后执行 `python3 -B roomdemo/registry/config_check.py`（不带参数；请勿使用屏蔽同目录导入的 `-I`）。该入口仅依赖 Python 3.9+ 标准库与随包打包的精确依赖模块（`roomdemo/registry/` 下的 `apps.py`、`registration.py`、`layout.py`、`startup.py`、`startup_targets.py`、`inventory.py`、`network.py` 及 `config_check.py`），无需 `kubectl`、`openssl`、联网或源码目录。

```sh
python3 -B roomdemo/registry/config_check.py
```

核对契约与内容：

1. **双不可变 Secret 拆分**：`deploy/apps.py` 为全部四个默认运行角色（`account`、`room*`、`player*`、`gate-*`）生成仅含唯一键 `config.json` 的不可变 `Secret/{name}`，并以直接只读卷挂载到 `/conf`（移除 `secret.items` 映射）；仅为 `room*` 与 `player*` 另行生成独立不可变 `Secret/{name}-uuids`（仅含 `user_uuid` 与 `spaces_uuid`），不挂载至任何卷，仅经由环境变量 `secretKeyRef` 注入 `PANTHEON_USER_UUID` 与 `PANTHEON_SPACES_UUID`。自 R67 起，`room*` 保留 `/conf` 直接只读挂载、可写 `/run/pantheon` 控制卷（`emptyDir`）、独立不可变 UUID Secret 与精确启动参数 `-conf /conf`（不再携带或要求 `/gamedata`），而 `player*`（含 `player-init`）继续保留游戏表与 `-gamedata /gamedata`。`deploy/local.py` 将 `{name}-uuids` 一并纳入成组创建、计划清单、恢复与预览脱敏，不漏建、不弱化 `registration.py`。
2. **正式注册与严格键集自检**：`config_check.py` 使用真实 `apps.resources` 生成的非删密内存清单，按模拟 Kube 持久化方式将 Secret 交给正式 `registration._pods` 核验挂载与内容，并额外核对精确键集、不可变标志、UUID 引用与值及未挂载边界，覆盖默认四角色以及 `items`、额外配置键、漏 UUID Secret/错引用等反例。全部通过时退出码为 `0` 且末行输出单独一行 `CONFIG_OK`；传入多余参数或任一核验失败均以非零状态退出且不输出 `CONFIG_OK`。

边界与回退说明：本离线自检仅以内存清单模拟 Kube 持久化 Secret，不连接真实集群、不部署服务，也不替代源仓与 `deploy/` 单元测试。如需回退，按 `deploy/` 快照还原并另建空目录整体回退至 R53 独立包（`roomdemo-r53-darwin-arm64.tar.gz`），勿混用各版程序。

### Lares Account 配置模板与端口对齐

发行包在 `roomdemo/account/` 内随包提供受 Git 跟踪的安全配置示例模板与说明：

- `roomdemo/account/README.md`：Lares Account 模板字段、环境变量、端口与启动模式说明。
- `roomdemo/account/configs.tmpl/config.yaml`：对齐正式注册契约（健康端口 `0.0.0.0:8000`、HTTP `${POD_IP}:8100`、gRPC `${POD_IP}:9100`，并补齐 `label.zone`、`data.redis.cluster` 及合法 Kratos 字符串占位符）。
- `roomdemo/account/configs.tmpl/registry.yaml` 与 `roomdemo/account/configs.tmpl/secret.yaml`：etcd 注册与三项 AES 密钥占位模板。

使用与安全边界：

- 包内仅包含受 Git 跟踪的安全示例模板，**绝不打包**任何真实私钥、本地 `configs/` 文件或生产凭据；开发者部署时须自行复制模板并填写目标环境的实际连接地址与凭据，缺项或不可注册地址会在正式 `Scan → serve` 启动期被拒绝（`PANTHEON_SCHEMA_MODE=init` 一次性建表分支保持不变）。
- 随包 `service.example.json` 的 `account_url` 已同步对齐为 `http://127.0.0.1:8100`；部署或联调时请改为实际 Account 服务地址（非回环须用 HTTPS）。既有客户端（含 `roma-service`）继续支持通过配置自选任意合法地址与端口（例如仍指向旧部署的 `8001` 端口），不强制硬编码端口。详情见 [SERVICES.md](SERVICES.md#配置与账号准备)。

### 共用注册控制器与按代回收

在空目录解压后执行 `python3 -B roomdemo/registry/registry_demo.py`（不带参数；请勿使用会屏蔽同目录导入的 `-I`）。包内 `roomdemo/registry/` 原样打包了父目录 `deploy/` 的 `layout.py`、`registration.py`、`controller.py` 与 `registry_demo.py`，复用现有 `DEV`/`local` 与固定端口注册契约，兼容既有单 etcd 拓扑并支持同集群显式多地址端点组，不另建第二套回收协议。

1. 在原主服务布局上可选扩展固定节点 `broadcaster-0`（独立 `boot` 与 `challenge` 租约，无 Janus `votes`）与 `notice-0`（同 `account` 两端点，无独立 `boot`）。启动写入前会执行预检：不支持的角色或拓扑、多地址端点组/集群号绑定不合法、启用 `broadcaster-0` 却缺少合法的 `PANTHEON_BROADCAST_CALLERS` 直连来源名单，或启用 `notice-0` 却未满足公告表就绪前提（`notice_schema_ready`，正式环境须先由运维显式执行 `./roomdemo/lares-notice-schema init` 完成 `public.notices` 初始化，并为运行角色预置表读写权限与序列 `USAGE`，再由运行角色通过 `verify` 校验；运行期不再执行 DDL，不要求也不依赖授予运行角色 `CREATE` 权限），都会在写入前拒绝。
2. 正式控制器（`controller.py`）与注册核验（`registration.py`）按顺序掌控启动与重启前置、按代排空、`released`、业务对账、持久意图与 `clear_pending`，并在显式多地址模式下将固定端点组、集群号、进程配置与持久状态绑定一致，所有 `etcdctl` 读写、清理与恢复共用该固定端点组（不依赖单一失联节点执行命令），恢复时拓扑不符即拒绝；外部进程启停/排空、持久介质、业务核账与 Kube/etcd 通过显式适配器注入。
3. 演示覆盖 7 节点两代正常启停、按代回收与同名节点重启（两代进程身份完全隔离）、同集群显式多地址端点组预检/绑定/切换与恢复拒绝，以及写前预检拒绝、外来 `pending`/广播投票拒绝、错代排空回执拒绝、在途未排空拒绝、业务核账返回未知拒绝、清理提交丢回复后持久化意图生效（重建控制器仅允许只读 `status` 查询，阻断重发与重启）。成功时在末行 `REGISTRY_OK` 前输出单独一行 `MULTI_ENDPOINTS_OK` 且退出码为 0；传入多余参数返回退出码 2 且不输出 `REGISTRY_OK`。

替代与运行边界：`registry_demo.py` 仅用进程内内存 Kube/etcd 适配器、模拟节点进程运行时与模拟业务核账替代外部集群、真实进程与数据库依赖，适配器不伪造回执、不代行控制器状态转换或校验逻辑。该命令仅演示可调用的控制器能力，不是新的部署入口，不会激活或部署服务，不修改默认 sim/bench 拓扑，也不创建 etcd 集群、构建镜像、变更集群或数据库权限、连接真实环境或重开已裁剪验证。

### 公开消息

单独运行 `--broadcast`。程序只启动 `roma-broadcast`，在本机临时回环端口模拟 Redis 对端。实际使用 Roma 的广播服务、路由分组、消息编码和 Redis 客户端，无需安装 Redis。

服务端先统计无路由的人数，再按端点合并发布。下面每行都是同一份 5 人名单的一次独立调用。17 和 18 共享一个端点。请区分人数与端点数。

| 本地场景 | 无路由人数 | 确认端点 | 拒绝端点 | 结果未知端点 |
| --- | --- | --- | --- | --- |
| 所有人都没有地址 | 5 | 0 | 0 | 0 |
| 正常端已读，慢端暂停后恢复，另一端拒绝 | 1 | 2 | 1 | 0 |
| 只收到第一个回复就断开 | 1 | 1 | 0 | 2 |
| 首条回复为零订阅，随后断开 | 1 | 1 | 0 | 2 |

全部无路由时不发布。部分失败和回复未知时不会整批重发。随后程序在临时回环端口启动正式 HTTP 和 gRPC 入口。名单外的直连地址即使带上伪造的转发头，也无法发布。失权或依赖不可用时两个入口均拒绝新请求。恢复依赖后 HTTP 广播成功一次。再让一条 gRPC 广播等待模拟 Redis 回复，进入排空后两个入口都不再接单，释放回复只确认一次。同时程序捕获双端服务日志并核对常规与异常路径均不透传敏感请求内容，正常模式下直接输出“广播日志脱敏核对通过”。这里用本地节点模拟注册有效性，不连接 etcd。最后演示单推和全服广播。

同一个客户端先查到空地址，再把目录从 A 切到 B，单推会跟随切换。C 明确拒绝，Z 回复零订阅。最后分别丢弃一次单推和一次全服广播的回复，程序会显示结果未知，并核对各次只发出一条发布命令。看到“完成 · 公开多播 · 部分失败未重发”且退出码为 0 表示全部场景符合预期。

确认只表示 Redis 回复了发布结果，订阅数可以为 0。该旧入口（`python3 roomdemo/run.py --broadcast`）只验证默认 Redis 发布路径，不接入 Janus 下行连接、真实 Redis 集群或玩家私密下行。慢消费者暂停读取与 Redis 延迟回复也是两种不同的情况。Janus HTTP Push 仍永久禁用，Janus gRPC `PushService.Push` 默认禁用、仅在显式配置 `PANTHEON_GATE_BROADCAST_CALLERS` 后接受受信直连的全服公开公告推送，玩家私密下行继续走绑定流。包内 `--broadcast` 仅覆盖 HTTP 与 gRPC 服务端请求日志脱敏核对；内部 gRPC 客户端 `NewConn` 日志脱敏由 Go 测试单独验证；框架监听/发现日志与 OTel 追踪日志不在本项声明范围内。

#### 全服公开广播直连网关下行核对

在空目录解包后直接运行 `./roomdemo/janus-room --downlink`（独立直接执行，不新增 `run.py` 模式或命令行参数，纯本机回环，所有超时有界）。该入口复用 Janus 真实生产 TCP + WS + KCP + gRPC Push 网关、真实加密客户端握手收包与同目录 `roma-broadcast` 正式直连广播服务，用于核对全服公开广播直连网关下行链路（R52 初始支持 TCP，R71 新增慢端防护，R75 统一扩展至 TCP/WS/KCP 三传输共用同一 `Service`），与旧入口 `python3 roomdemo/run.py --broadcast`（默认 Redis 发布路径）职责独立、互不替代。

```sh
./roomdemo/janus-room --downlink
```

执行与核对过程（复用静态双网关与三步 `roma-broadcast` 流程）：

1. `janus-room --downlink` 在本机回环端口自启两套正式 Janus gRPC Push 网关（TCP/WS 含首次在内最多尝试 3 次，仅遇 `EADDRINUSE` 在清理成功后至多重试 2 次；KCP 构造即绑定 `:0` 取实际地址，并按逆序清理）：`gw1` 挂载同域（`blue`/SID `1`）不同 UID 的真实加密 TCP、WS（原生帧）与 KCP（单 smux 流）客户端（三协议共用同一 `Service`，经统一正式 `afterBroadcastConnect`/`afterBroadcastDisconnect` 先发布再登记），`gw2` 挂载匹配 TCP 客户端，并保留错色、错服（同 Zone 不同 SID）对照客户端。
2. 第一步：调用同目录兄弟程序 `./roomdemo/roma-broadcast --downlink 127.0.0.1:<port1>,127.0.0.1:<port2>` 向 `blue`、SID `1` 发送单条公开公告 UTF-8 正文 `"公告一"`；子程序核对直连发送成功并输出独立行 `DOWNLINK_SENT`（退出码 `0`）。`gw1` 的 TCP、WS、KCP 三端与 `gw2` 的 TCP 端各自解密核验 `mod=7, seq=1` `"公告一"` 恰一次；随后真实断开 `gw1` 的 WS 客户端并等待网关广播登记数下降。
3. 第二步：将第二个网关地址替换为未监听端口，调用 `./roomdemo/roma-broadcast --downlink-partial 127.0.0.1:<port1>,127.0.0.1:<port3>` 发送 `"公告二"`；子程序核对按网关回执为 `queued,unknown` 且无业务重发，输出独立行 `DOWNLINK_PARTIAL`（退出码 `0`）。`gw1` 仍在连接的 TCP 与 KCP 各实收 `"公告二"` 一次且无重发（已断开 WS 零投递）。
4. 第三步：重连 `gw1` 的真实 WS 客户端，同时在 `gw2` 注册 16 个受控预填满队列的慢端 Worker（每个慢端经合法独立会话与正式路径登记，仅模拟传输队列满边界，由 `PushGuarded` 实际等待队列或期限并记录尝试次数，结束按原 Worker 引用精确注销，绝不在测试宿主合成回执或替代调度/分类），`gw2` 真实 TCP 客户端照常接收；随后调用同目录仅回环兄弟命令 `./roomdemo/roma-broadcast --downlink-slow 127.0.0.1:<port1>,127.0.0.1:<port2>` 经正式 `BroadcastWithReport` 发送 `"公告三"`，严格核对 `rpcErr` 非 `nil`、非 `ErrUnavailable` 且按网关回执严格为 `[queued,partial]` 后输出唯一独立行 `DOWNLINK_SLOW_PARTIAL`（退出码 `0`）。
5. `janus-room --downlink` 独立核对：第三步中 `gw1` 的 TCP、重连 WS、KCP 三端与 `gw2` 真实 TCP 端各实收 `"公告三"` 一次、`gw2` 16 个满队慢端各恰好尝试一次、原错色与错服（同 Zone 不同 SID）对照端全程三步均零投递且无重发，证明健康端不受单端慢或断连影响；全部通过后依次输出三个唯一独立 LF 标记 `DOWNLINK_SLOW_OK` → `DOWNLINK_TRANSPORT_OK` → 末行 `DOWNLINK_OK` 且退出码为 `0`（由 `roomdemo/check.py` 强制校验三标记均唯一独立、使用 LF 行尾且严格按该顺序出现，缺漏、旧两标记、重复、前后缀、倒序或 CRLF 均拒绝）。退出阶段底层网络库日志可能输出 `stop by trigger` 或 `TcpListener use of closed network connection`，均属正常关闭提示，判定仅以退出码 `0` 与上述三个独立标记为准。任一失败、传入多余/混用参数、缺失兄弟程序 `roma-broadcast`，或向 `roma-broadcast --downlink` / `--downlink-partial` / `--downlink-slow` 传入缺失、多余或非回环地址时，均以非零状态退出且严禁输出任何成功标记。

新旧入口与协议约束：

- **仅扩展全服公开 `Broadcast`（静态与动态互斥）**：默认未设置 `PANTHEON_BROADCAST_GATES` 且未设置 `PANTHEON_BROADCAST_DISCOVERY` 时，Broadcaster 沿原 Redis `gate.broadcast.message` 发布，HTTP 与 gRPC 行为保持不变。启用静态 `PANTHEON_BROADCAST_GATES`（1–16 个唯一受信静态 `IPv4:port`）或动态 `PANTHEON_BROADCAST_DISCOVERY=1`（显式空值、非法取值或两者并存均在依赖初始化前拒绝启动）后，仅 Broadcaster 原授权 gRPC `Broadcast` 改为逐网关一次有界直连 Janus gRPC `PushService.Push`（无业务重试，不回落 Redis），HTTP `Broadcast` 启用期明确返回 501 拒绝（避免丢失按网关回执），单推 `Push` 与多播 `Multicast` 不变。
- **冻结公开公告下行契约（R52 首次冻结，R58 正式登记，R75 扩展至 TCP/WS/KCP，R76 新增动态发现；既有线格式与 gitlink 冻结）**：R52 最初冻结该公开公告下行契约，R58 已在顶层 `api/api-client`（`d96efe8`）与随包 `roomdemo/contract/`（`packet/packet.proto`、`module/modules.proto`、`sequence/announcement.proto`、`docs/client-frames.{json,md}`）正式登记 `ModuleID.Announcement=7` 与 `AnnouncementSeq.PublicNotice=1`；R75/R76 均保持既有子模块指针不变（Janus `deps/fabrica-net` 固定 `247dba6`、Roma `deps/fabrica-net` 固定 `7567678`），既有 `Packet` 线格式、模块 `1..6` 及三仓全部子模块 gitlink 保持冻结不变。两侧严格校验单条公开公告专用 `Packet`：`mod=7`（不占用客户端既有 `1..6` 或握手）、`seq=1`、`obj=0`、`data_version=0`、`data` 为 `1..1024` 字节合法 UTF-8 纯文本且不含控制字符，私信及一切其他载荷均拒绝。`PushRequest.body` 直接投影，通过单值 gRPC metadata `x-pantheon-color`（`[a-z][a-z0-9-]{0,31}`）与 `x-pantheon-sid`（规范正 `int64`）精确匹配已认证存活的 TCP、WS、KCP 会话（当前 Lares 签发本服正 `ServerId`，公开广播 `SID` 用于范围匹配，旧零票仅在 `PANTHEON_SID` 默认未显式配置且 `CS` 为 `0` 或 `1` 时按兼容条件映射至 `1`）。
- **信任网前提、真实回环与满队边界**：两端均仅限受信隔离内网，由上游完成业务鉴权。Broadcaster 绑定静态受信网关清单或按同 `profile`/`color` 读取 etcd 一致快照，Janus 以 `PANTHEON_GATE_BROADCAST_CALLERS` 校验精确直连 IPv4 白名单（默认禁用、不信任转发头、HTTP Push 永久禁用）。入队计数与状态仅代表写入网关单写队列的结果，不承诺玩家端实收，也不自动重发或补发：静态清单模式（`PANTHEON_BROADCAST_GATES`）下 `BroadcastWithReport` 回执按固定配置顺序排列，可据此定位受影响网关；动态发现模式（`PANTHEON_BROADCAST_DISCOVERY=1`）下回执仅按该批快照的 `boot` 升序返回状态，不含网关身份或快照版本，仅凭回执或事后重读注册中心均不能定位具体失败网关；两种模式下收到 `partial`/`failed`/`rejected`/`unknown`（非 `OK`、非 `ErrUnavailable`）或无有效结果 trailer 时均禁止自动重发，须待下游恢复后由上层业务决定是否另发新公告。下游 Janus 单个或局部慢端队列满或单连接断开均不阻塞同网关其他健康会话（TCP/WS/KCP）及其他绑定流，慢端恢复或注销释放后后续公告自动恢复正常 `queued`。随包 `--downlink` 中 `gw1` 的 TCP/WS/KCP 与 `gw2` 的 TCP 走真实本机回环收发，而 `gw2` 的 16 个满队慢端为受控队列边界替身（不依赖外部网络或 P10）；跨协议同 UID 换代、非法 WS Origin、端口争用、错域、慢/断清理以及确定性 500ms/3s 慢端时序、排空、非法来源与失回执由 Janus 与 Roma 源仓测试覆盖。
- **历史适用范围与回退顺序**：R71 仅覆盖 TCP 会话与双标记（`DOWNLINK_SLOW_OK` → `DOWNLINK_OK`），仅适用于回退至 R71–R74 时期；R75 统一覆盖静态双网关（2 目标 + 2 对照端，错色与同 Zone 不同 SID 错服）TCP/WS/KCP 三传输并要求三标记（`DOWNLINK_SLOW_OK` → `DOWNLINK_TRANSPORT_OK` → `DOWNLINK_OK`），自 R76 起继续完整保留并与下方独立动态发现入口 `--downlink-discovery` 并行。正式环境切回默认 Redis 发布时，必须**先停 Broadcaster 直发（移除 `PANTHEON_BROADCAST_DISCOVERY` / `PANTHEON_BROADCAST_GATES`），再停 Janus 接收（移除 `PANTHEON_GATE_BROADCAST_CALLERS`）**；R76 回退至 R75 时源码切回 Janus `645a95c` 与 Roma `93e8cfa`，本地交付目录异常时另建空目录整体回退至 R75 自足交付目录，勿混用各版程序（更早历史回退基线见 [SERVICES.md](SERVICES.md#网关直连广播慢端防护与上游下游恢复r71)、[SERVICES.md](SERVICES.md#网关直连广播多传输接入tcpwskcp与三标记核对r75) 与 [SERVICES.md](SERVICES.md#全服公开广播动态网关发现r76)）。

#### 全服公开广播动态网关发现核对（R76）

在空目录直接运行 `./roomdemo/janus-room --downlink-discovery`（独立直接执行，完整保留上方 `./roomdemo/janus-room --downlink` 静态三标记入口不变；两模式均仅接受各自规范单开关，拒绝重复、混用及 `=` 赋值变体，纯本机回环、有界超时）：

```sh
./roomdemo/janus-room --downlink-discovery
```

执行与核对过程：

1. `janus-room --downlink-discovery` 复用 Janus 正式回环拓扑启动 `gw1 = A`（同域不同 UID 的真实加密 TCP、WS 原生帧、KCP 单 smux 流）、`gw2 = B`（真实 TCP）、错色与错服（同 Zone 不同 SID）两个对照端以及未监听端口 `D`。
2. 单次调用同目录兄弟程序 `./roomdemo/roma-broadcast --downlink-discovery <A> <B> <D>`（三个独立且互不相同的 `127.0.0.1:<canonical_port>` 参数，仅代表外部注册事件数据而非投递清单；拒绝缺参、多参、重复、非回环、非规范端口、逗号拼接、混参及 `=` 赋值参数）。
3. 单个存活的 `roma-broadcast` 进程内运行真实 `Publisher → Broadcaster → GateDispatcher`，仅用内存原始 `Get` 记录源替代外部 etcd 注册源（保持 Janus 真实 6 键、6 端点元数据格式，每批均混入合法外色干扰记录且绝不选中，关键批次前刷新 4 秒准入，零业务重试），连续发送 7 批公开公告（正文依次为 `"发现1"` 至 `"发现7"`）并逐批校验真实回执：① 仅 `A`（`queued`）、② `A + B`（`queued,queued`）、③ 仅 `B`（`queued`）、④ 空集（同时核验 gRPC `Unavailable` 且无结果 trailer，客户端返回 `downlink.ErrUnavailable`）、⑤ `A'`（`C` boot 复用 `A` 地址）+ 过时未监听 `D`（`queued,unknown` 且业务失败带完整报告）、⑥ 发现错误（同时核验 gRPC `Unavailable` 且无结果 trailer，客户端返回 `downlink.ErrUnavailable`）、⑦ 仅 `A'`（`queued`）；正常清理后 `roma-broadcast` 的 `stdout` 仅输出 `DISCOVERY_SENT\n`（LF）。
4. `janus-room --downlink-discovery` 核对 `A` 的 TCP、WS、KCP 三端各精确按序收到 `发现1, 发现2, 发现5, 发现7`，`B` 仅收到 `发现2, 发现3`（摘除后零新包），错色与错服（同 Zone 不同 SID）对照端全程零收包且无重发；任一错误、取消或关闭失败不输出成功标记；全部清理完成后 `stdout` 仅输出唯一独立行 `DOWNLINK_DISCOVERY_OK\n`（LF）且退出码为 `0`（由 `roomdemo/check.py` 严格校验独立单行、LF 行尾及缺兄弟程序/双端坏参/标记泄露反例）。

生产配置与边界提示（完整规则见 [全服公开广播动态网关发现（R76）](SERVICES.md#全服公开广播动态网关发现r76)）：

- **显式开关、每批快照与回执边界**：正式环境以 `PANTHEON_BROADCAST_DISCOVERY=1` 开启（默认关闭，与 `PANTHEON_BROADCAST_GATES` 互斥，显式空值/非法值/并存均在依赖初始化前拒绝；均未设沿用 Redis）。每批复用既有 etcd 客户端对 `/microservices/janus.gate.interface/` 做一次有界全量读取，拒绝 `nil`/分页/损坏/重复/冲突/`>16`/空集/超时（均返回 gRPC `Unavailable` 且不附结果 trailer，客户端对应 `downlink.ErrUnavailable`，绝不回落 Redis），按 `boot` 升序并发单推（单网关 3 秒超时、无代理、无重试）并在批次结束后关闭全部连接。动态发现回执仅按该批快照的 `boot` 升序输出状态、不含网关身份或快照版本，仅凭回执或事后重读注册中心均不能定位具体失败网关，且严禁自动重发。
- **作用域与同域信任**：动态发现不承诺在发现层按 `SID` 过滤，仅使用本进程 `profile`、`color` 与合法正公告 `SID`；多服模式（`PANTHEON_MULTI_SID=1`）下同时强制路由头 `pantheon-broadcaster-sid` 与公告 `SID` 均等于本进程 `SID`（旧静态模式跨服行为不变）。同色不同服网关可能收到推送 RPC 并返回 `empty`（绝不向不同 `SID` 会话投递），因此要求同色网关处于同一受信域并共享一致的 `PANTHEON_GATE_BROADCAST_CALLERS` 白名单。
- **受控演示边界**：包内 `--downlink-discovery` 仅用受控内存 `Get` 源替代外部 etcd 注册中心并将目标地址限制于本机回环（不依赖真实 etcd、外网或 P10），不替代真实生产 etcd 发现、租约续期与生产网络回执验收。

#### 调用已部署的 Broadcaster

`--broadcast` 只演示本机发布，不连接已部署的服务。以下接口供受信集群内部发布公开消息。HTTP 与 gRPC 各自注册同一套 PushService，入口中间件负责异常恢复、元数据、追踪、指标和日志。两端都依赖网络隔离和上游身份及权限检查。广播 HTTP/gRPC 服务端及内部 gRPC 客户端的请求与异常恢复日志仅记录固定摘要字段（`role`、`transport`、`operation`、`result`、`duration`），不透传收件人、请求载荷、错误原文、reason、panic 值或堆栈；框架监听/发现日志和 OTel 追踪不在该脱敏声明内，既有回执语义、错误链、尾部报告与排空行为不变。调用前确认部署地址、允许的消息类型与接收范围，不能直接向玩家开放。私密下行请走玩家绑定流。

正式服务启用前须同步更新配置。新版本使用 `roma.broadcaster.service`，节点名以 `broadcaster-` 开头且全局唯一。使用同一受信、地址全寿命稳定的 etcd 集群（兼容旧单地址；多地址在 YAML `etcd.endpoints` 配置 1–16 个去重地址并设置 `PANTHEON_ETCD_CLUSTER_ID`）、Redis 和主服务同样的控制目录与槽位清理流程。健康端口为 8000，HTTP 为 8100，gRPC 为 9100。旧端口配置需迁移。使用模板时设置 `PANTHEON_NODE`、`PANTHEON_POD_IP`（业务 IPv4）、`PANTHEON_REDIS_ADDR`、`PANTHEON_ETCD_ENDPOINT`（或 YAML 多地址与 `PANTHEON_ETCD_CLUSTER_ID`）及对应凭据。为进程提供独占的控制目录 `/run/pantheon/control`。

设置 `PANTHEON_BROADCAST_CALLERS` 为逗号分隔、无空格、互不重复的直连 IP，例如 `192.0.2.10,192.0.2.11`。缺失或格式不合法会阻止启动。该限制只检查实际网络对端，不能区分同一代理或 NAT 后的多个调用者，代理必须在转发前完成授权。名单外的 HTTP 调用收到 403，gRPC 收到 PermissionDenied。

独立健康端口的 `/readyz` 需要注册和 Redis 均健康。先运行服务程序的 `-drain-status` 查看本代 ID，再以 `-drain <ID>` 停止接单，确认排空后停止进程。停机时最多等 30 秒让在途发布取得结果。超时、注销失败或失权都不能视为正常退出。不得因结果未知重发。

| gRPC 方法 | HTTP JSON | 调用要求 |
| --- | --- | --- |
| Push | `POST /push` | 传 `color`、正数 `uid` 和 `bodies`。按当前目录查询单个端点，无路由则不发布。单推不按 `sid` 选路 |
| Multicast | `POST /multicast` | 传 `color`、非空且不重复的正数 `uids` 和 `bodies`。一次读完整名单，按端点合并发布 |
| Broadcast | `POST /broadcast` | 传 `color`、目标 `sid` 和 `bodies`。默认向 `gate.broadcast.message` 发布一次，不查个人路由；启用 `PANTHEON_BROADCAST_GATES`（静态）或 `PANTHEON_BROADCAST_DISCOVERY=1`（动态发现，两者互斥）后仅 gRPC `Broadcast` 改为直连 Janus 网关发送单条 `mod=7, seq=1` 公开公告，HTTP `Broadcast` 明确返回 501 拒绝 |

服务需要 Redis，单推和多播还需要对应颜色下有效的 Janus 路由记录。请求体遵循 `broadcaster.service.push.v1`。每个 PushBody 的模块、操作号、对象、数据版本和序列化内容由调用双方约定（启用直连网关模式时 `Broadcast` 仅接受单条 `mod=7`、`seq=1`、`obj=0`、`data_version=0` 且 `data` 为 1–1024 字节无控制符 UTF-8 文本的公开公告）。HTTP 按 Protobuf JSON 编码，字节字段用 Base64。颜色用于选路，身份与发布权限由上游核对。

需要区分部分结果时，多播优先使用 gRPC 客户端的 `MulticastWithReport`（通过 `roma-multicast-v1` 尾部元数据传递缺路由人数、确认/拒绝/未知端点数）；启用直连网关模式的全服公开广播优先使用 gRPC 客户端的 `Publisher.BroadcastWithReport`（解析并校验 `x-pantheon-gates` 与 `x-pantheon-results` 尾部元数据：静态清单模式按配置顺序可定位单网关，动态发现模式仅按该批 `boot` 升序返回状态且不含网关身份或快照版本，仅凭回执或事后重读注册中心均不能定位失败网关，见 [全服公开广播直连网关下行配置](SERVICES.md#全服公开广播直连网关下行配置)）。HTTP 没有这两份尾部报告，成功响应中的 `pushed` 或 `pushed_uids` 也不能作为送达凭据。服务进程内保留原始错误链，跨网络时请按状态和可用报告判断。缺少报告、报告矛盾、部分失败或结果未知时均不要自动重发。

多服模式（显式设置 `PANTHEON_MULTI_SID=1`）下，Broadcaster 按单服进程绑定并在注册元数据中增加 `pantheon.sid`（共 7 键；单服保持 6 键不变），目录查询切换至按服目录域 `janus.gate.interface.sid.<N>`（单服含显式 `PANTHEON_SID=7` 仍用 `janus.gate.interface`），同时禁用 Broadcaster HTTP 业务入口；受信内部 gRPC 调用须由官方仓内客户端附带独立单值头 `pantheon-broadcaster-sid` 并按同色 + `SID` 发现，绝不将无认证或缺 `SID` 的多服调用回落到单服。该分服选路 `SID` 与旧静态公开广播（`PANTHEON_BROADCAST_GATES`）的目标 `SID`、IPv4 白名单、作用域及回执约束相互区分且旧单服语义不变；启用 R76 动态发现（`PANTHEON_BROADCAST_DISCOVERY=1`）的多服进程额外要求 `pantheon-broadcaster-sid` 与公告目标 `SID` 均等于自身 `SID`；信任边界限定于受信隔离内网，不宣称防御内网伪造（详见 [多服隔离与受控跨服只读（R74）](SERVICES.md#多服隔离与受控跨服只读r74) 与 [全服公开广播动态网关发现（R76）](SERVICES.md#全服公开广播动态网关发现r76)）。

### 角色解锁、升级和重载

运行 `--unlock`，请保留可执行文件旁的 `catalog` 目录。此模式只运行本地 `roma-player`，无需数据库或网关。

玩家 17 起初拥有角色 1。获得 5 份材料后仍不足以解锁角色 2。再获得 1 份，余额达到 6，随后扣至 0。加料返回时角色已经解锁。程序分别核对事件和余额通知中的 5、6、0，以及扣料后唯一一次角色 2 解锁通知。

接着给角色 1 升级。只有 20 份道具 3 时，升级失败，等级和材料不变。补齐 2 份道具 4 后，角色 1 升到 2 级，两项材料都扣至 0。通知可能先于保存到达。

程序接着停止第一代玩家，核对保存版本和写权释放。新的管理器从同一个内存仓读取 BSON 快照，必须看到 2 级角色 1 和 1 级角色 2、三项材料余额 0、原来的保存版本。第二次加载不创建玩家，不再次授予、扣料或保存。正常退出会显示“重载核对通过”。

这个流程演示同一进程中的重新加载，不能据此推断进程崩溃后的恢复结果。若数据目录缺失，请重新解压完整发行包。可使用 R6 的独立包运行升级前的流程。

### 离线操作结束时登录与空闲退场时重连

运行 `--player-idle`，约需 16 秒。这个模式在 `roma-player` 中运行真实玩家管理器和背包逻辑，使用包内数据表与内存仓。请保留 `catalog`。

演示先用包内时钟给出连续在线的四秒。23:59:59 时当天已在线 100 秒，累计 200 秒。到 00:00:03 触发一次秒回调，当天应为 3 秒，累计 204 秒。立即登录并重新加载后，时长应保持不变。程序不调整电脑时钟。

接着观察两名玩家退出。包内存储适配器让第一人释放失败，第二人的回复暂时延迟。等待超时时仍有 1 人未退出。第二人最终返回结果未知，排空完成后仍有 1 人未决，首个错误保持不变。排空完成只表示不再有退出任务，不能据此补写或断定数据已保存。

随后在独立内存仓以开发身份执行一次离线发奖。释放写权时，80 毫秒期限的登录会超时，下一次登录在原期限内等到释放后读到 1 份奖励。保存或释放失败、结果未知时停止交接，不重放业务。随后换一个空仓演示空闲退场。

1. 玩家 17 断开后在宽限期内重连，沿用第 1 代写权，获得 1 份道具后下线。
2. 等待正常的 15 秒空闲宽限期结束。内存仓将第一次释放延迟半秒。一条等待 80 毫秒的连接应超时退出。下一条连接在原本的 2 秒内等到释放完成。
3. 第 2 代读到同一份道具，余额仍为 1，版本仍为 2。旧会话不能再提交操作。两代都已释放写权，程序才报告完成。

这是同一进程内的交接。要查看 Janus 与 Roma 之间的绑定，请使用下一个模式。若电脑休眠或调度长时间暂停，可重跑或退回 R8 整包。

### 玩家登录、调时与服务重连

运行 `python3 roomdemo/run.py --player`。此选项不能与 `--room` 或 `--idle` 同用。

第一段使用独立内存存档。演示程序签发临时票据，通过本机 TCP 连接 Janus 网关，通过 Player 和 Room 两条隧道访问 Roma。保留 `catalog`，无需接入 Lares 或外部数据库。

1. 玩家 17 登录，看到英雄 1 和道具 3 初始余额 10。这里执行正式新玩家初始化。单独的 `--unlock` 从零准备材料，两个模式的起始余额不同。
2. 开发时间加快 30 分钟，查询应显示偏移后的时间。登录与心跳仍使用实际时间。连续两次正常心跳成功后，偏快 120 秒的请求应被拒绝，再发正常心跳应当成功。
3. 改名为 Nova17。用本地开发命令准备 1 个礼包 1、5 份道具 5（碎片）并放满道具 1。开包返回礼包号 1 和容量不足。清空道具 1 后再次主动开包，核对奖励明细。必得的碎片使总量达到 6 份，解锁英雄 2 并扣除 6 份。两笔请求分别发起，未确认的命令不会自动重发。
4. 玩家 17 使用同一连接创建房间 72。玩家 82 申请加入，17 审批。双方分别读取成员。自 R70 起，仅在该组合演示（`janus-room --player-journey`）的网关玩家分支启用公会并赋予正 `SID`，对接关闭公会的 `roma-room`：在首个房主连接关闭前，先发送一次公会请求验证返回 `GuildCodeUnavailable`（`code=5`）且不拆断连接，再在同一连接上完成一次 Room 操作与一次 Player 心跳均成功，随后由 `janus-room` 精确单独输出一行 `GUILD_DISABLED_ISOLATION_OK`（由 `roomdemo/check.py` 校验恰出现一次独立行，缺少、重复或带前后缀均拒绝；原有首尾输出、行为及 `--guild`/`--guild-health` 保持不变）。房主在断开前和重连后都能看到本人 17 和成员 82。
5. 玩家 17 断开。服务保存并释放，再由新管理器从同一存档重载。再次登录核对开包后的余额、已耗尽的礼包、英雄 1 和 2 以及新昵称，开发时间偏移仍为 30 分钟。连续心跳成功后调时归零，查询和心跳都应恢复到实际时间。服务重新保存并核对偏移。

客户端用票据对应的 UID 执行身份核对。玩家资料中的 ID 是编码字符串，房间中的创建者和成员使用十进制字符串。两种表示都必须与相应 UID 一致。房间成员资格以当前房间详情为准。玩家和房间分别确认保存后，才开始第二段。

英雄等级表缺失、重复或从起始等级起断级时，服务会在建档前退出。可用独立副本重放下面的例子。第一次运行应报告英雄 1 引用的等级表 1 缺失。恢复配置后角色 1 升到 2 级，重载结果一致。

```sh
trial=$(mktemp -d)
cp -R roomdemo "$trial/"
printf '%s' '[]' > "$trial/roomdemo/catalog/HeroLevel.json"
python3 "$trial/roomdemo/run.py" --unlock --verbose
cp roomdemo/catalog/HeroLevel.json "$trial/roomdemo/catalog/"
python3 "$trial/roomdemo/run.py" --unlock
```

可在解包目录旁运行下面的命令，观察初始英雄引用错误。只改临时副本。第一次应提示 `HeroConstant` 和 `99999` 并退出，玩家服务不会就绪。还原配置后重新运行，玩家 17 能正常建档和重载。若建档回调失败，管理器释放写权，允许在版本 0 重新创建。已有正式存档不会自动补发。

```sh
trial=$(mktemp -d)
cp -R roomdemo "$trial/"
printf '%s\n' '{"ID":1,"Hero":[99999]}' > "$trial/roomdemo/catalog/HeroConstant.json"
python3 "$trial/roomdemo/run.py" --player
cp roomdemo/catalog/HeroConstant.json "$trial/roomdemo/catalog/"
python3 "$trial/roomdemo/run.py" --player
```

第二段使用另一份空存档，单独演示加载与服务发现。

1. 玩家 17 首次加载时，第二条连接加入等待。第二条连接超时退出后，首条才继续完成加载并关闭。
2. Janus 通过服务发现选择 Roma，在原玩家仍处于重连宽限期时绑定。随后把该节点从候选中移出。旧流必须先断开，空列表时的新绑定必须失败。
3. 原节点重新加入。同一玩家用新会话再次绑定，仍使用最初的激活和写权，旧流保持失效。
4. 看到“完成 · 玩家 17 · 第 1 代 · 已保存并释放”且退出码为 0 表示成功。若电脑休眠或进程长时间被挂起，可能超出 15 秒宽限期。重新运行可从头开始。

`roma-player` 使用正式玩家管理器、用户持久化逻辑和 Player 隧道，内存保存 BSON 快照。第一段由 `janus-room` 的玩家模式复用 TCP 客户端与网关。第二段由 `janus-player` 使用 Janus 路由和 gRPC 客户端，进程内发布服务列表并模拟仓库读取阻塞。两段均不接入真实服务注册中心。

### 双人房间

房间玩家通过 Janus 绑定隧道操作，不能直接调用 Room 的开发 HTTP 接口。演示先让公开发布目录模拟拒绝连接。两人登录加房主换连共触发 3 次登记失败，程序应显示“公开发布受限”，正常完成审批与双方重读。空闲回收后的重读另有 2 次登记。

审批后，在房主原连接上观察三次详情读取。仅模拟 Redis 发布探测失败时，网关就绪检查返回 503，暂停新连接和新绑定。已有有效绑定的详情请求仍转发 1 次。随后模拟注册健康失效，网关返回 `gateway unavailable`，转发 0 次。恢复健康后单独发起第三次读取，转发 1 次，仍能看到成员 17 和 82。期间不重新建房或审批。空闲回收后的只读步骤不重复这段故障。

演示使用正式准入判断和下游路由。本地进程在本次运行期限内提供模拟的注册和服务健康结果，不操作真实 Redis 或 etcd。登记失败不保证公告送达，整体故障时也不承诺部分业务可用。[开发服务的实际注册条件](SERVICES.md#当前-janus-服务端注册限制)区分本地默认值和自定义部署。

不加参数或使用 `--room`。默认房间号为 72。可输入 1 至 9223372036854775807 的十进制整数。程序自动执行以下操作。

1. 用户 17 创建房间。用户 82 申请加入，此时访客看不到成员和申请名单。
2. 用户 82 尝试批准自己的申请，网关返回 `ErrUnauthorized`。房主仍看到成员 `[17]` 和待审 `[82]`。
3. 房主保留原连接并在同一网关重新握手。新连接必须读到成员 `[17]` 和待审 `[82]`。核对后客户端关闭旧连接，使用新连接审批。重连失败或视图不符合预期会停止流程。
4. 房主批准后，两名用户都看到成员 `[17 82]` 和空待审列表。
5. 加上 `--idle` 时，两人离开，网关退出。Roma 继续运行，等待约 30 秒。它确认第一代房间成功释放后，启动器再启动一个网关。两名用户重新握手，只读取原房间。应看到两行“回收后重读”，成员均为 `[17 82]`。Roma 核对第二代激活、两次释放、快照不变和恢复阶段没有保存。默认运行跳过这一步。
6. Roma 停服并核对内存中最后保存的房间。看到“完成”和快照版本且退出码为 0 才算成功。

可加 `--verbose` 查看网关诊断日志。连接关闭时底层网络库可能输出 EOF 或监听关闭提示。若出现“演示失败”，检查两个程序是否都存在、可执行且本机允许回环通信。程序不会自动重试业务写入。按 Ctrl+C 可中止演示。重新运行会从空房间目录开始。

### 公会跨服申请、离线审批与空闲回收重载

在空目录解包后运行 `python3 -B roomdemo/run.py --guild`（与 `--room`、`--idle`、`--player`、`--player-idle`、`--unlock`、`--admin`、`--inventory`、`--broadcast`、`--service`、`--inspect` 互斥，可配合 `--verbose` 查看网关诊断日志）。同时 `./roomdemo/janus-room --help` 恢复以退出码 `0` 正常输出帮助信息，不触发业务执行。

```sh
./roomdemo/janus-room --help
python3 -B roomdemo/run.py --guild
```

Python 启动器仅负责编排子进程启停、回环地址核验、阶段顺序衔接与有界超时控制，不代行业务逻辑或协议编解码：

1. 启动同目录 `./roomdemo/roma-room --guild`（固定公会 ID `72`，Room 与 Guild 使用独立进程内内存仓，仅替代外部存储与发现依赖），读取并严格校验其 stdout 首行 `READY 127.0.0.1:<port> <boot>`（仅接受纯数字 IPv4 回环端口，拒绝主机名与非回环地址，禁止外部出站连接）。
2. 依次运行三个全新的 `janus-room` 子进程，且每阶段均在确认 `roma-room` 输出对应空闲释放行之后才启动下一阶段：
   - **阶段 1（`janus-room --guild setup --addr <addr> --boot <boot>`）**：在 `blue` 颜色下同时创建同号 Room `72` 与 Guild `72`（验证同号互不干扰）；会长 UID `17`（SID `1`）建会，跨服玩家 UID `18`（SID `2`）与 UID `19`（SID `3`）申请入会；核对非会长审批拒权、他人重复建会冲突、同会长重复建会与重复申请的幂等不重复写，以及按角色裁剪的可见性后全部断开。子进程退出码 `0` 且末行输出 `GUILD_OK`，随后等待 `roma-room` 输出 `GUILD_IDLE 3`。
   - **阶段 2（`janus-room --guild approve --addr <addr> --boot <boot>`）**：会长 UID `17` 重连，在申请人离线状态下批准 UID `18` 取得第 2 个成员席位；继续批准 UID `19` 返回满员拒绝（`code=3`），再次批准已入会 UID `18` 幂等返回现状且不递增版本；断开后子进程退出码 `0` 且末行输出 `GUILD_OK`，随后等待 `roma-room` 输出 `GUILD_IDLE 4`。
   - **阶段 3（`janus-room --guild restore --addr <addr> --boot <boot>`）**：空闲释放后重新连接，验证冷恢复读回持久化版本 `4` 以及会长、成员、剩余申请人/访客的成员与申请列表视图；断开后子进程退出码 `0` 且末行输出 `GUILD_OK`，随后等待 `roma-room` 输出 `GUILD_IDLE 4`。
3. 关闭 `roma-room` 标准输入（EOF）触发正常联合排空，等待 `roma-room` 核验释放与持久化不变量并输出 `GUILD_SAVED 4` 后以退出码 `0` 结束。
4. 全部步骤通过后，`run.py --guild` 输出摘要并以末行独立 `GUILD_OK` 和退出码 `0` 结束；任一阶段失败、超时或参数错误都会清理子进程并以非零状态退出，绝不输出 `GUILD_OK`。

核心协议与行为契约（R53 首次冻结，R58 已在顶层 `api/api-client` `d96efe8` 与随包 `roomdemo/contract/` 正式登记 `ModuleID.Guild=8` 与 `sequence/guild.proto` `101..104` 及 `docs/client-frames.{json,md}`；既有 `Packet` 线格式、模块 `1..6` 与三仓全部 16 个子模块 gitlink 保持冻结不变；完整部署参数与字段表见 [公会独立域与 Room 同宿部署配置](SERVICES.md#公会独立域与-room-同宿部署配置)）：

- **域规则与隔离**：公会作为独立业务域与 Room 同宿，仅限同一 `profile`/`color` 与全局唯一 `UID`；`SID` 为经认证会话选择的正数服号（非权限凭据），支持同色跨服操作与玩家加入多公会。每会 `UID` 唯一，上限 2 名成员（含会长）与 32 条待审申请，先提交批准者取得最后席位；满员后保留原待审申请但不可批准，新申请返回满员；支持离线审批，无离开、解散、改职或推送通知；未批准申请仅会长可见，普通成员仅见成员列表，访客与申请人仅见自身角色状态。
- **独立单帧二进制契约**：使用独立 Packet `mod=8`（`seq`：`101` 创建、`102` 申请、`103` 批准、`104` 详情），固定正数 `route_id` 为公会 ID，`Obj` 仅由 Janus 归一化，`data_version=0`，禁止分片与压缩，`isPush` 恒为 `false`，操作人 `UID`/`SID` 严格取自已认证会话。请求 `Data`：`101`/`102`/`104` 严格 1 字节 `[0x01]`，`103` 严格 9 字节 `[0x01]` + `target_uid`（8 字节大端正 `int64`）。响应 `Data`：前 2 字节为 `[0x01, code]`（`0` 成功、`1` 禁止、`2` 冲突、`3` 已满、`4` 不存在、`5` 不可用、`6` 无效）；非零 `code` 严格仅 2 字节；`code=0` 续接 `snapshot_version`（8 字节大端正 `int64`）、`self_role`（1 字节：`0` 访客、`1` 会长、`2` 成员、`3` 申请中）、`member_count`（1 字节 + 若干 16 字节 `uid`/`sid` 条目，会长固定首位）与 `applicant_count`（1 字节 + 若干 16 字节 `uid`/`sid` 条目）。版本 `0` 仅为不可见保留，创建握手断连不建会；非创建访问不存在或未提交 `v0` 记录时由 Roma 返回 `NotFound "guild missing"`，Janus 本地回复 `code=4`（绝不将未知系统错误伪装为不存在）。
- **边界与回退顺序**：本地 `--guild` 入口使用单进程内存仓替代外部 MongoDB、Redis 与 etcd，不改动 `deploy/` 控制器，**不构成真实 MongoDB 副本集、多实例接管或生产环境验收**。正式环境保持原有 Player/Room 主账号 `admin.pantheon`、`pantheon` 库及 `schema.Verify` 不变；Room 入口在载入 Kratos 通用配置源去前缀前精确过滤 `PANTHEON_GUILD_MONGO_SOURCE` 与 `PANTHEON_GUILD_UUID` 两个原键（不修改进程环境，仅隔离 Room 通用配置缓存，不宣称未枚举 `os.Environ`），无论开关启闭均不进入通用配置缓存；未启用 `PANTHEON_GUILD=1`（默认关闭）时不解析这两项、不入通用配置缓存、不建立连接；仅在 Janus 与 Roma 双端均设置 `PANTHEON_GUILD=1` 时，由 Roma `guild.NewProduction` 专门读取校验无 `mongodb://` 前缀的独立专用连接源 `PANTHEON_GUILD_MONGO_SOURCE`（独立账号 `admin.pantheon_guild`）与 `PANTHEON_GUILD_UUID`，经同一专用连接通过权限/UUID/索引启动只读校验后启用（完整手工初始化、专属授权与 URI 参数约束见 [公会独立域与 Room 同宿部署配置](SERVICES.md#公会独立域与-room-同宿部署配置)）。回退时必须**先关闭 Janus 侧 `PANTHEON_GUILD` 路由并排空核对在途请求，再关闭 Roma 侧 `PANTHEON_GUILD`，全程保留 `pantheon_guild` 数据库数据不删表**；确需回退服务端源码时切换至 Janus `9e7a136` 与 Roma `8b9a9ca`，仅本地演示包异常时另建空目录整体回退至 R52 独立包（`roomdemo-r52-darwin-arm64.tar.gz`），勿混用各版程序。

### 房间运行范围

`run.py` 负责启动、传递进程地址、限制等待时间及汇总退出结果。`janus-room` 在本机启动 Janus 网关和两名用户的加密 TCP 客户端。客户端使用正式封包和房间号。网关按会话识别用户，经 gRPC 连接独立的 `roma-room`。Roma 执行房间命令、审批、视图过滤和检查点保存。

本地适配器临时签发两个账号的短期票据，使用静态服务发现与单进程内存仓。数据随进程退出而清空。只在可信单用户环境使用，内部 gRPC 仅绑定回环，未配置生产网络隔离。空闲回收前后使用同一个 Roma 进程。第一阶段演示同一网关上的正常换连，未验证旧连接拒写或跨网关撤权。房间流程不包含 Lares 登录服务、Player 服务、跨进程持久化、集群准入或故障接管。

## 从源码构建

在包含同版 Roma、Janus、Lares、顶层 `api/api-client` 源码、各自固定的三个 Fabrica 子模块及父目录 `deploy/`（含 `layout.py`、`registration.py`、`controller.py`、`registry_demo.py`、`network.py`、`inventory.py`、`startup_targets.py`、`startup.py`、`apps.py`、`config_check.py`、`config_bundle.py`）的工作区根目录，使用 Go 1.27.5 和 Python 3.9+。构建器默认读取兄弟目录 `janus`、`lares`、`deploy` 和 `api/api-client`（可通过 `--janus`、`--lares`、`--deploy`、`--api-client` 指定），编译打包十二个演示二进制（含自 R73 新增的 `lares/app/account/cmd/accountdemo` → `roomdemo/lares-account`，整包共 60 个文件），将 `run.py`、`check.py`（纯标准库包内自足、只读本地检查器，默认 `full` 串联全部本地回归并保留 `--scope r54|r55`）、`README.md`、`SERVICES.md` 与两个示例 JSON 复制到 `roomdemo/` 根目录，将 Roma 的 `gen/gamedata/json` 数据表复制到独立包共享目录 `roomdemo/catalog/`（供 Player、`settle` 与旧 `mercury` 使用，Room 本身已解耦不依赖表目录），将 `deploy/` 上述十一个非 Git 文件按精确快照原样复制到 `roomdemo/registry/`，从 `lares` 仅验证并复制受 Git 跟踪的 `app/account/README.md` 与 `app/account/configs.tmpl/{config.yaml,registry.yaml,secret.yaml}` 到 `roomdemo/account/`（严禁打包未跟踪文件、`app/account/configs/` 或任何真实密钥），将七个正式服务二进制（`player`、`room`、`settle`、`broadcaster`、`gate`、`account`、`notice`）、旧独立命令行工具 `mercury`（`mercury/cmd`，与 R58 公开门面 `mercury/client` 及 `run.py --mercury` 相互独立）及离线启动配置检查脚本 `check.py` 打包至 `roomdemo/startup/`，并将顶层权威四份 `.proto`（`packet/packet.proto`、`module/modules.proto`、`sequence/announcement.proto`、`sequence/guild.proto`）、`docs/client-frames.{json,md}` 与 `SHA256SUMS` 复制至 `roomdemo/contract/`。首次从源码构建需要可访问 Go 模块代理或已准备依赖缓存。构建使用各仓 go.mod 中的本地替换，忽略开发机 go.work。请指定尚不存在的输出文件名。

解包后除分项命令外，可在空目录直接运行单命令本地归并检查 `python3 -B roomdemo/check.py roomdemo`（详见 [SERVICES.md](SERVICES.md#本地检查器归并与双标记断言r68)、[SERVICES.md](SERVICES.md#公会跨侧开关错配隔离r70)、[SERVICES.md](SERVICES.md#网关直连广播慢端防护与上游下游恢复r71)、[SERVICES.md](SERVICES.md#在线自动发货冗余查询治理r72)、[SERVICES.md](SERVICES.md#服务端权威选服与错服隔离r73)、[SERVICES.md](SERVICES.md#多服隔离与受控跨服只读r74)、[SERVICES.md](SERVICES.md#网关直连广播多传输接入tcpwskcp与三标记核对r75) 与 [SERVICES.md](SERVICES.md#全服公开广播动态网关发现r76)；仅为本地只读检查，不读取工作区源码、不修改包内文件、非生产门，外层包 `SHA256SUMS` 由包外验收前后比对）。既有分项入口如下——多服同号双在线与受控跨服只读（`PANTHEON_MULTI_SID=1` 双 `roma-player --multi-sid` 分别设 `PANTHEON_SID=1` 与 `PANTHEON_SID=7` + `PANTHEON_PROFILE_SOURCES=1`、`lares-account --multi-sid` 未设 `PANTHEON_SID` 同账号依次签出 `SID=1`/`7` 两行 R73 JSON，连同 32 字符小写十六进制 AES 密钥经匿名管道交给仅设 `PANTHEON_MULTI_SID=1` 的 `janus-room --multi-sid`，验证同 `UID=1114368` `blue` `zone=1` 两服同时加密 TCP 登录、分别改名 `NovaOne`/`NovaSeven`、重取票重连冷读、`1→7` 受控只读本人已提交昵称 `NovaSeven` 且目标服零额外激活/写入、逆向 `7→1` 拒绝保连接与双边心跳，末行唯一 `MULTI_SID_OK 1 7`：`python3 -B roomdemo/run.py --multi-sid`，详见 [SERVICES.md](SERVICES.md#多服隔离与受控跨服只读r74)）、服务端权威选服（`PANTHEON_SID=7`/`1` 双 `roma-player --sid-journey`、`lares-account --sid` 与 `janus-room --sid` 经匿名管道传递 32 字符小写十六进制 AES 密钥与单行票据 JSON，验证 `CS=0` 登录改名 `Nova73`、`CS=7` 重连重读、错服拒绝及错票后原连接可用，末行唯一 `SID_OK 7`：`python3 -B roomdemo/run.py --sid`，详见 [SERVICES.md](SERVICES.md#服务端权威选服与错服隔离r73)）、离线权威契约核验与回放、`mercury/client` 发送后失同步保护与换连查证恢复，以及由正式 `Worker.Exchange` 统一管理认证的真实回环 TCP `tcp.NewClient → fabrica-net Dialog → mercury/client → guild.Runtime` 成功收发、空闲公告、干净停机与握手失败拒绝闭环演示（`python3 -B roomdemo/run.py --mercury`；详见 [SERVICES.md](SERVICES.md#公告公会正式协议与-mercury-客户端验证r58)、[SERVICES.md](SERVICES.md#活跃文档协议口径对齐r63) 与 [SERVICES.md](SERVICES.md#mercury-真实-tcp-dialog-帧释放与停机闭环r69)）、经 `./roomdemo/janus-room --downlink` 联调 `roma-broadcast --downlink` / `--downlink-partial` / `--downlink-slow` 验证静态双网关 TCP/WS/KCP 多传输直连公开公告、WS 真断连与重连、部分失败不重发及 `gw2` 16 个满队慢端防护（严格三标记唯一独立 LF 行 `DOWNLINK_SLOW_OK` → `DOWNLINK_TRANSPORT_OK` → 末行 `DOWNLINK_OK`，详见 [SERVICES.md](SERVICES.md#网关直连广播多传输接入tcpwskcp与三标记核对r75) 与历史说明 [SERVICES.md](SERVICES.md#网关直连广播慢端防护与上游下游恢复r71)）、经 `./roomdemo/janus-room --downlink-discovery` 单次联调 `roma-broadcast --downlink-discovery <A> <B> <D>` 验证基于每批一致快照的动态网关发现 7 批演练（含外色干扰、增删、空集、换代加过时不可达与发现异常，清理后仅输出独立行 `DOWNLINK_DISCOVERY_OK`，详见 [SERVICES.md](SERVICES.md#全服公开广播动态网关发现r76)）、经 `python3 -B roomdemo/run.py --player` 复现 Janus 启用公会对接关闭公会 Room 时的 `code=5` 不可用隔离与同连接 Room/Player 正常收发（精确独立行 `GUILD_DISABLED_ISOLATION_OK`，详见 [SERVICES.md](SERVICES.md#公会跨侧开关错配隔离r70)）、通过 `./roomdemo/roma-player --delivery` 与 `roomdemo/startup/settle delivery-status` 执行自动兑现空闲轻量 `HasPending` 探测（保持每秒查询一次）、新单同轮 `Get` 对账、冲突阻断及只读支付异常订单诊断（末两行相邻精确输出 `DELIVERY_DIAG_OK` 与 `DELIVERY_OK`，详见 [SERVICES.md](SERVICES.md#支付异常订单只读诊断与奖励静态预检r59) 与 [SERVICES.md](SERVICES.md#在线自动发货冗余查询治理r72)）、通过 `python3 -B roomdemo/startup/check.py` 完成七服务启动分类、Room 解除全量 `gamedata` 依赖双证与五类路径自检及旧独立 `startup/mercury` CLI 启动保护离线核验（详见 [SERVICES.md](SERVICES.md#room-解除全量配置表依赖与双证自检r60)、[SERVICES.md](SERVICES.md#旧-mercurycmd-cli-启动错误保护与离线自检r64) 与 [SERVICES.md](SERVICES.md#room-交付层与服务入口解耦对齐r67)）、通过 `./roomdemo/roma-player --check-progression` 与 `--admin` 验证 `RechargeProduct` 的 `Price`/`ProductID`（`1..MaxInt64`）启动范围拦截（详见 [SERVICES.md](SERVICES.md#商品价格与-sku-启动范围校验r61)），以及查阅 `settle purchase` 坏表 `stage=catalog_load` 分类与异常订单纯只读人工核对步骤（需另备包外最小只读配置 `$conf/config.yaml`，详见 [SERVICES.md](SERVICES.md#settle-purchase-坏表分类与异常订单纯只读核对r62)）：

```sh
python3 -B roomdemo/check.py roomdemo
(cd roomdemo/contract && shasum -a 256 -c SHA256SUMS)
python3 -B roomdemo/startup/check.py
python3 -B roomdemo/run.py --multi-sid
python3 -B roomdemo/run.py --sid
python3 -B roomdemo/run.py --mercury
./roomdemo/janus-room --downlink
./roomdemo/janus-room --downlink-discovery
python3 -B roomdemo/run.py --guild
python3 -B roomdemo/run.py --guild-health
python3 -B roomdemo/run.py --player
./roomdemo/roma-player --check-progression
./roomdemo/roma-player --delivery
./roomdemo/startup/settle --help
./roomdemo/startup/mercury --help
```

回退说明：R76 交付沿用独立自足 `roomdemo/` 目录（不附 `.tar.gz`，共 60 个文件，完整保留 R75 `--downlink` 三标记、R74 `--multi-sid`、R73 `--sid` 及既有全部本地模式，禁止 P10 与外部网络）。R76 仅更新 Janus 与 Roma（保持 Janus 真实 6 键/6 端点注册、`deploy/`、Janus `deps/fabrica-net` `247dba6`、Roma `deps/fabrica-net` `7567678` 及既有公开公告协议不变），新增显式开关 `PANTHEON_BROADCAST_DISCOVERY=1` 的每批一致快照动态网关发现及独立核对入口 `./roomdemo/janus-room --downlink-discovery`（清理后仅输出 `DOWNLINK_DISCOVERY_OK`）。R76 源码回退至 R75 基线为 Janus `645a95c`、Roma `93e8cfa`（其余仓位保持 Lares `c50ad66`、`api/api-client` `c1092da`、`api/api-server` `efeec52`）；若仅本地交付目录异常，另建空目录整体回退至 R75 自足交付目录，勿混用各版程序。

如需自行从源码打包为 `.tar.gz` 归档（可选，解包后再于 `roomdemo/` 的父目录运行 `python3 -B roomdemo/check.py roomdemo`）：

```sh
python3 -B roma/tools/roomdemo/build.py roomdemo-r76-darwin-arm64.tar.gz
# 可选：在空目录解压后执行检查
tar -xzf roomdemo-r76-darwin-arm64.tar.gz && python3 -B roomdemo/check.py roomdemo
```

文件名按 macOS Apple Silicon 举例。在其他平台构建时请按目标平台命名。移除解压目录即可卸下本地演示，不会安装后台服务。
