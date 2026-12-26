# P10.1 本机压测工具

在 Go Pantheon 父目录执行，需要 P9 的 verification/ownership/pair、verification/entity/pair、Janus 和已固定的三个 Fabrica 子模块。Go 工具链及模块按 Roma 仓说明离线准备。构建默认只接受干净检出。独立复审时设置 PANTHEON_ROOT 指向原工作区父目录，用待审检出中 run.py 的绝对路径启动。未初始化的子模块使用原工作区与候选指针一致的干净检出。

```sh
(cd roma && go test -race -count=1 ./tools/capacity/...)
(cd roma/tools/capacity && python3 -B -m unittest test_resources test_run test_storage)
python3 -B roma/tools/capacity/run.py --clients 8 --seconds 30 > /tmp/capacity-local.json
python3 -B roma/tools/capacity/run.py --race --clients 4 --seconds 10 > /tmp/capacity-race.json
```

先核对退出码和 passed。--compile-only 只验证构建，--dev 允许工具目录有未提交改动，均不能用于验收。保持标准错误可见。失败的请求使该连接停止发包，计划不完整时保留已有事件并判失败。启动、采样或退场异常可能只产生标准错误。终止时向总入口发送一次 SIGTERM，等待发压器、网关、房间依次退出，异常清理给每个子进程 12 秒，超时强制回收并判失败。

## 工作负载

总入口为 Roma 和 Janus 分别构建测试程序，使用内存仓、受控发现、临时测试登录与真实回环 TCP、WebSocket 和 gRPC。发压器是独立 Go 可执行程序。测试进程预建 72 号房，房主 17。每位访客独占一条连接，奇偶交替选择 TCP、WS。每连接先预热一次，测量时只读同一房间，核对包头、授权视图、创建者和创建时间。网关收到的访客详情数须等于成功数加预热数。退出时核对版本、成员、写权释放和监听器关闭。

默认每人 25 Hz，5 秒分窗。--clients 接受 2 至 128 的偶数，--seconds 为 1 至 120，--hz 为 1 至 25，--window 为 1 至 30。范围表示工具限制。高请求量可能触发命令去重窗口等限制。比较突发时先以 --hz 1 测错峰，保持同样参数再加 --burst。任一批漏发或开始调用的时间跨度超过 2 ms 就不能证明对齐。

- 事件 ID 从 1 开始。错峰计划时间为 (ID-1) 除以总目标 RPS，突发按整批编号除以单人 Hz，向下取整至纳秒。Sent 为客户端开始调用时刻，End 含回包验证，两者相对于计划起点。client_peak 表示重叠调用数。任何连接前次请求未结束时跳过该节拍，调度迟到整周期也不追发。
- 延迟从计划时间算起。每个协议按计划窗口分别计算，保留尾窗。成功至少 95%，错误、拒绝和超时为零，成功 P99 ≤ 50 ms，最大 ≤ 1 s。Histogram 为纳秒频数，合并时先加计数再求分位。无法确定原因的断流不计作明确拒绝。
- samples 按秒记录三个进程的累计 CPU 秒、RSS 字节、FD 和线程数。runtimes 独立记录两个服务进程的 GC 周期、上次 GC 存活堆及协程数，首次 GC 前存活堆可为零。采样各用相对时钟。未采集网卡和真实存储数据。
- pressure 来自单独的 Roma actor 组件实验。固定两个活跃键、单键深度 64，阻塞执行者并观察入队、取消补位、两类拒绝、对照键和排空恢复。入队观察依赖 Group.Do 准入后进入 select 时读取 Context.Done。更改该调用顺序需复核探针。该结果不能证明网关传递了明确的背压原因。

本地验收只覆盖工具与上述链路。没有使用 Lares、Player 心跳、生产加密、跨机发现、真实存储或成员写入，不能据此估算在线玩家上限或横向扩展效率。

## P10.2 本机真实存储

下列命令从父目录运行。需要 D2 实验室的离线镜像和本机工具，使用独立副本时先把 PANTHEON_ROOT 设为原父目录，使用副本中 storage.py 的绝对路径。输出必须是全新的目录。只接受实验室直接启动的子进程，复用其归属检查。不要把真实业务配置传给测试程序。

复现 `above` 和 `peak` 的满窗拒绝需要使用仍签发随机详情命令 ID 的旧 Janus 网关。省略 `--ordered` 仅沿用原验收判据，无法切换网关的签发方式。

```sh
python3 -B verification/ownership/lab/run.py -- python3 -B roma/tools/capacity/storage.py --out /tmp/capacity-sweep smoke light g32 g64 g128
python3 -B verification/ownership/lab/run.py -- python3 -B roma/tools/capacity/storage.py --out /tmp/capacity-hot below above peak
```

每档重新启动单个 Janus 进程、单个 Room 和独立发压器，分配新数据库及目录。真实 MongoDB 副本集、Redis、etcd 分别保存房间、目录和节点注册。房主先建房，访客预热，测量后用新房主连接核对，再排空并验证写权、存储状态和租约。使用测试登录与受控发现，无 Player 心跳。存储统计包括验证读取，read_ 前缀只记录预热后至网关退出期间的增量，涵盖房主复查。Redis 指标为池请求，etcd 只计 Range、Txn。

- smoke 在 16 个房间用 16 条连接、每人 2 Hz 测 5 秒。light 用 128 条连接每人 1 Hz。g32、g64、g128 使用对应连接数，每人 25 Hz，均在 16 个键上测 15 秒。
- below 和 above 分别以 16 × 17 和 12 × 23 次每秒访问单房 35 秒。peak 用 32 × 25 次每秒访问 12 秒。主测结束后保持原连接每人 1 Hz，分别等待 5、5、23 秒，再观察 10 秒。另两人全程访问另一房，每人 5 Hz。
- 压力档 above 和 peak 需要实际收到明确满窗拒绝。该档性能 passed 为 false，发压器退出 1。总入口按预期超限、冷房和恢复对照独立判定，其他失败返回非零。每档保存原始计划、终态、窗口、进程采样和网关对账，格式为 gzip JSON。正式验收另从头计算计划、时延和边界。任何中断按 lab README 核对本轮容器、目录和原生进程。

## P10.2.1 有序详情读

使用支持有序读的 Roma 和 Janus。在同一实验室按顺序跑完六档，竞态检查另起一轮。两轮各用一个新目录。

```sh
python3 -B verification/ownership/lab/run.py -- python3 -B roma/tools/capacity/storage.py --ordered --out /tmp/capacity-ordered smoke read272 read276 read800 readLong g128
python3 -B verification/ownership/lab/run.py -- python3 -B roma/tools/capacity/storage.py --ordered --race --out /tmp/capacity-ordered-race smoke read800
```

`--ordered` 只接受第一条命令中的六个档名。`smoke` 和 `g128` 沿用原参数。`read272`、`read276`、`read800` 分别复用 `below`、`above`、`peak` 的负载。`readLong` 将 `read800` 的主测延长到 35 秒，降频 5 秒后观察恢复 10 秒。四个 `read` 档名只能搭配 `--ordered` 使用，回执的 `case` 保留所选档名。

所有档位都要求 `passed=true`，发压器退出码为 0。按协议每 5 秒检查一次，拒绝、错误和超时均须为零，主测成功率至少 95%，冷房、过渡和恢复阶段不得漏发，成功 P99 ≤ 50 ms、最大 ≤ 1 s。入口只向 Janus 观测进程传入 `CAPACITY_ORDERED=1`。观测器逐访客检查从 1 开始连续签发的序号，`counts.by_uid_ordered` 记录各访客实测尾号，须与含一次预热的 `counts.by_uid_ok` 逐项一致。
