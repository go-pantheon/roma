# 独立访客发压管道 v2

仅供隔离控制器通过私有双向管道调用。禁用 TTY、日志转录和自动重启。命令只从运行期挂载读取凭据。管道不接受用户名、口令、令牌、密钥或地址。实际 UID、房号、登录映射和完整见证只在内存中核对，不能写入公开报告。控制器另存脱敏窗口、汇总和独立见证结论。

```text
/server -prepare -run <run>
/server -load -run <run> -index 0
/server -load -run <run> -index 1
```

`run` 为 32 位非全零小写十六进制。控制器先在持久账本中独占登记新 run、计划、进程角色和预算。每轮仅启动一次预置，成功后才启动一个或两个分片。各角色只能执行一次。进程无跨进程账本。失败或结果未知时停止整轮，取消同伴，只读对账，禁止重发或续跑。

## 帧

命令先写 stdout，控制器逐条读完再写 stdin。每行一个 UTF-8 JSON 对象，以 LF 结束，含 LF 最多 8 MiB，嵌套至多 12 层，所有数组合计最多 17408 个元素。每次交换最多 30 秒，同时受登录或窗口截止时间限制。示例省略实际随机值。

```json
{"v":2,"run":"1234567890abcdef1234567890abcdef","driver":-1,"seq":1,"op":"prepare","tag":"example","data":{}}
```

回复原样复制本端 `v,run,driver,seq,op,tag` 六项，只替换 `data`。`driver` 预置为 -1，发压为 0 或 1。每进程 `seq` 从 1 递增，`tag` 每次新生成。大小写和字段集合严格匹配，拒绝重复、缺项、多余字段、错批、提前 EOF 和未换行的尾帧。保留整数精度，禁用浮点中转。只有 `finish` 回复后立即关闭 stdin，再读 `result` 和退出码。

## 交换顺序

| `op` | 命令的 `data` | 控制器回复的 `data` |
| --- | --- | --- |
| `prepare` | `{}` | 下述计划对象 |
| `witness` | `{room,owner,kind}`，按 `Plan.Rooms()` 顺序逐间发送，含末尾对照房 | 独立实读的一条房间见证 |
| `load` | `{}` | `{plan,batch,rooms,login,origin,parts,windows}` |
| `join` | 仅双端，`{identity,login,fixtures,logins:[{slot,uid}]}` | 同轮另一端的完整 `join.data`，保留本端帧头 |
| `publish` | `{sum,window}`，按 `window.Index` 从 0 顺序发送 | 本端持久保存后回 `{saved:true,index,sum}`。双端须两份都已保存，另加 `peer`，值为对端同窗完整 `publish.data` |
| `finish` | `{batch,...汇总}` | 独立复核并持久记录结论后回 `{saved:true,rooms}`，随即关闭 stdin |
| `result` | `{result,stage,failure,...汇总}` | 不回复。异常时可直接收到此帧 |

- `plan` 采用 `workload.Config`，例如 `{"Profile":"G0","Readers":32,"Gates":1,"Protocol":"mixed","Seed":7,"FirstRoom":1000}`。按 `workload.New` 校验，Readers 上限 16384，实际档位另受预算约束。G0 仅预置对照房，G1/S/S-skew 预置 256 间及对照房，H 系列预置热、冷及对照房。服务 ID 固定 1，房型固定 4。
- 房间见证为 `{room,owner,type,created,version,open,sole,directory}`。前五项为正 int64，`created` 为 Unix 秒，`version` 为 1，后三项均须为 true。独立核对账号、写权、目录和多数读，确认开放、唯一成员为创建时入房的房主、申请及邀请为空。`rooms` 为按原顺序重新核对的完整见证数组，预置结束、发压前后均须一致。`batch` 从预置 `finish` 原样保留，绑定 run、计划和整批见证，只有收到 `PREPARED` 且退出 0 才可使用。
- `parts` 为 1 或 2，单端只用 0，H-burst 限单端。各端使用相同的未来 Unix 纳秒 `login` 和 `origin`，共同登录起点至预热起点须覆盖全部登录槽位及 join，预热起点在 24 小时内。预热 120 秒，随后 `windows` 为 10 至 2880 个 30 秒窗。双端按 `Plan.Part` 分配，控制器须核对两组登录完整互斥。单端由 generator 内部绑定，无 join。
- `window` 为 Go `windows.Window` 原始 JSON，时间和桶界用纳秒，`Users[].UID` 是字符串形式的逻辑槽号。`sum` 为原始 `window` 的 Go `encoding/json.Marshal` 字节的 SHA-256 小写十六进制。原样转发，禁止重算或平均分位。按 run、分片、窗序和摘要核对后再确认。控制器另行关联资源采样，核对单端基线与双端窗口，执行 `windows.Comparison`。
- 汇总字段为 `rooms,logged,closed,setup_beats,tail,tail_ok,sealed,failed,warm,measured`，其中 `rooms` 是数量，末两项为 `generator.Counts`。完整但超阈值的轮次也走 `finish`，最终仍失败。退出 0 对应 `PREPARED` 或 `CLIENT_OK`，仅表示本进程完成。1 为 `FAIL`，2 为 `PENDING`，3 为 `not_run`。非法参数退出 3 且无帧。缺终态、缺确认或退出异常均不能判通过。

## v2 同步约定

两种命令均只收发 v2。业务协议、计划和批摘要算法保持原样。以下字段全部必填，时间均为整数纳秒。原始窗口、批次、摘要和槽位仅用于私有核验，公开报告只取脱敏汇总。

- 首窗前由控制器在预热第 90 秒至第 120 秒前完成写权锁定，不增加交互。每窗 Users 增加 Path、Refused、WarmBeat、WarmOK、WarmMissedBusy、WarmMissedLate。Path 为计划详情组，G0 为心跳组。Refused 是该访客本窗详情 Busy 与 Full 之和。按 Path 与协议分别核对详情和心跳的计划、成功、拒绝。每人至少一次心跳成功。详情零成功仅允许所有计划详情都明确拒绝，保留完整窗口并判性能失败。
- 仅 Index=0 携带暖身计数，后续四个 Warm 字段均为 0。每人 WarmBeat=24，另三项按顺序表示详情成功、在途漏发、调度迟漏，之和为 4×Business，有详情者至少成功一次。按分片累加还原 warm，Busy、Full、Timeout、Errors、Late 均为 0。原始分片按 Path 合计后各组成功至少 95%，暖身不计分位。暖身不合格直接 FAIL，不能作为性能边界，不累计入 failed。
- 每个 Group 新增 OKSchedule、MaxOKLag。Seconds 每行新增 Schedule、OKSchedule、Histogram、MaxOKLag、MaxEnd。三个直方图依次为全部发送延迟、成功发送延迟、成功端到端耗时，均按 Due 所在秒分组，微秒向上取整，键为纳秒十进制串。秒行空图为 null 或 {}，组空图为 {}。MaxLag、MaxOKLag、MaxEnd 是对应集合精确最大值，空集为 0。成功发送逐桶属于全部发送，每个上界内累计完成不超过累计成功发送，MaxOKLag 不超过 MaxEnd 和 MaxLag。全部发送的末桶若全部成功，MaxOKLag 必须等于 MaxLag。核对最大值所在桶及逐秒累加等于整窗，MaxEnd 取最大值对应组 Max。组 OK=0 时 P99 为 null，否则取成功桶第 OK−floor(OK/100) 项。
- 两分片分别验证完整性、计划、身份、逐人覆盖和调度。分片 Passed 为诊断，按组累加计数及同界桶、取最大值后重新计算。详情成功至少 95%，P99 至多 50 ms，心跳全部成功，明确拒绝、错误、超时、掉线均要求为零。双端 failed 都按合并后未通过的计量窗数填写。
- tail、tail_ok 分别为尾探针尝试和成功连接数。每条原连接在计量截止加 BeatPhase 发一次独立心跳，不计入 warm、measured 或 setup_beats。成功完成要求两项等于 logged 和 closed，预置均为 0。
- result 独有 failure，无请求定位时为 null，否则为 {Stage,Group,Outcome,Late,Slot,ID,Window,Due,Sent,End}。Late 为布尔值，仅完整迟到超时为 true。分片取帧头 driver，Slot 为整数逻辑槽，ID 从 1 起跨暖身与计量连续编号。Stage 为 exchange 或 tail，Window 预热为 -1，尾探针为 windows。时间相对 origin。Outcome 为 mismatch、duplicate、disconnect、timeout 或 error。先查关联与内容，完整正确响应耗时恰好 1 秒成功，超过记原窗 Timeout 和附属 Late 各一次，FAIL。未确认断流或无完整响应的超时为 PENDING。未封窗诊断只随 result 返回，不能补算成功或重发。

## 客户端驻留

启动命令固定为 `/server hold`，不增加参数，沿用 `/startup check-hold` 检查 PID 1。只有该驻留命令读取 `PANTHEON_BENCH_HOLD`。`seed`、普通冒烟命令、`-prepare` 和 `-load` 的执行与回执规则不变。

| 环境变量 | 驻留期限 |
|---|---|
| 未设置（普通冒烟） | 10 分钟 |
| `round` | 30 分钟 |
| `soak` | 25 小时 |

变量值必须精确匹配。显式空串、大小写变化、附加空白和其他值均立即静默退出 3。驻留到期或收到取消信号（包括 SIGTERM）时静默退出 0。驻留不发送业务帧，退出 0 不能证明预置或负载成功。

普通冒烟模板不得设置该变量。控制器按 Pod 实际启动时间和期限计算剩余预算，起跑前须确认能覆盖准备、登录、预热、计量及收尾。预算不足即停止，不续租、不重投。业务结果仍须独立核对终态帧、确认、命令退出码和见证。

## 固定 G1 私有观测 v3

仅以下入口启用，普通命令和 v2 不协商升级。控制器独占登记 run，禁止跨批复用、重连、重投或降级。

```text
/server -prepare-observed -run <run>
/server -load-observed -run <run> -index 0
```

固定 G1、256 读者、单 Gate、mixed、Seed 为十六进制 5031304731 对应的十进制整数、FirstRoom 为 1099511627776。单分片，预热 120 秒后计量十个 30 秒窗。目标偏移 0 至 255，空出 256，对照房为 257。

帧头顺序沿用 v2，v 为 3，seq 从 1 连续递增，每帧新 tag。沿用 8 MiB、原截止、finish 后 EOF 和 result 规则。按下列顺序发送紧凑 JSON，整数为十进制。摘要均为对应对象的紧凑 UTF-8 字节（不含 LF）的 SHA-256 小写十六进制。

1. 两入口均在原首帧前依次发四次 clock，数据为 `{sample,unix_ns}`，回复 `{sample}`。编号 0 至 3，首值为零，后续携带上次收帧时的 Unix 纳秒。四次与首个 prepare 或 load 共用 30 秒。控制器核对三次时钟区间、偏差与往返上限，未证即停。
2. load 完成登录和 Bind 后，预热前发 ready，数据为 `{plan,origin,rows}`。plan 为窗口计划摘要。rows 按数字 slot 升序，每项 `{slot,uid,connection,protocol,peer}`。UID 来自登录核验，每条会话独立生成 16 随机字节并编码为 32 位小写十六进制。peer 来自 TCP 或 WS 的 RemoteAddr。控制器核对 gate-a Service ClusterIP 和对应端口 7001 或 7002，独立见证唯一就绪后端。回复 `{saved:true,ready}`，ready 为请求 data 摘要。未确认不得开始预热。
3. publish 发送 `{window,sum,observed,observed_sha256}`。前两项内容沿用 v2，后者为 observed 摘要。observed 为 `{run,plan,origin,index,sum,ready,rows}`，逐槽升序发送 `{slot,connection,room,detail_ok,beat_ok,warm_detail_ok,warm_beat_ok}`。room 取实际详情调用目标，连接须与 ready 一致。封窗成功数依次取 BusinessOK、OK 减 BusinessOK、WarmOK、WarmBeat，末两项仅首窗有效。尾心跳单列。控制器须核对绑定和计数并持久化两份脱敏证据后，才回复原 `{saved:true,index,sum}`。

UID、连接标识、peer、原始帧仅限私有内存。落盘使用逻辑别名、计数和摘要。缺证、时序错误或意外断流均不得签通过。CLIENT_OK 仅表示客户端完成，应用 boot、连续性及双冷启复现须独立见证，容量仍为 not_run。
