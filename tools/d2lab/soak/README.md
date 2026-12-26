# D2 双网关持续负载

在 Go Pantheon 父目录运行。需要工作区的 `verification/ownership/lab`、`verification/ownership/pair`、`verification/entity/pair`，以及本机 OrbStack 离线镜像、PostgreSQL、Redis 和 lsof。只接受当前 lab 子进程。使用同一版 D2 契约，不连接历史写者。两个进程分别承载两个 Janus 实例和两个 Roma Room 实例。使用 pair 的临时登录凭据、受控发现、真实 TCP、WS、gRPC 和业务存储。未接 Lares、客户端加密或线上服务发现。

```sh
export PATH="$PWD/.pantheon-tools/bin:$PATH" GOCACHE=/tmp/pantheon-build-501 GOMODCACHE=/tmp/pantheon-modcache GOLANGCI_LINT_CACHE=/tmp/pantheon-lint GOTOOLCHAIN=local GOMAXPROCS=4 GOPROXY=off MISE_LOG_LEVEL=error
python3 -B roma/tools/d2lab/soak/run.py --self-test --race --lint
python3 -B verification/ownership/lab/run.py -- python3 -B roma/tools/d2lab/soak/run.py --seconds 10 --race
python3 -B verification/ownership/lab/run.py -- python3 -B roma/tools/d2lab/soak/run.py --steps
python3 -B verification/ownership/lab/run.py -- python3 -B roma/tools/d2lab/soak/run.py --seconds 120
python3 -B verification/ownership/lab/run.py -- python3 -B roma/tools/d2lab/soak/run.py --seconds 1800
```

独立检出时在父目录设置 `export PANTHEON_ROOT="$PWD"`，把上面的 `roma/tools/d2lab/soak/run.py` 换成该检出中的绝对路径。Roma 应用源码始终由脚本位置确定。缺少本地 Fabrica 子模块时只使用父目录相应服务下与 Git 指针一致的干净检出，通过临时 Go 工作区构建。原有 lab 仍从父目录 Roma 构建环境就绪探针。离线自测和实库预检允许 Roma 的 `tools/d2lab` 有改动。正式运行要求四仓全树干净。保存控制台输出时保留命令退出码，给 1800 秒任务至少 2400 秒外层预算。

## 样本和失败条件

- 预热创建 72、74、76 号房。两人通过不同网关加入 72，另两人各持一房。预热 50 批后开始计时。每 40 ms 先发出所有连接的详情请求，再依次校验包头、路由、连接、序号、成功码和完整房间 protobuf。每条连接至多一个在途请求。尾延迟包含同批前序读取及校验。错过的完整周期不追发。
- 稳态每秒目标 100 次详情，每个传输各 50 次。`--steps` 依次保持 4、16、32 条连接各 30 秒，新增连接各用独立房间，目标分别为 100、400、800 次。每 10 秒交替用 TCP 或 WS 新登录一条短连接，创建、查询并关闭一个新房间。短连接独立运行，各阶段和连接清理耗时单列。热读按自身窗口计时，失败也必须等本窗的短连接全部退出。每个窗口结束后采样、核对并同步两端，计入总墙钟。测试拦截器的命令 ID 集合仅在窗口内查重。
- 每端每窗实际吞吐至少达到目标的 95%，P99 不超过 50 ms，单次不超过 1 秒，冷流程不超过 2 秒。按升序第 ⌈n×p⌉ 项报告分位数。有效窗口总长至少达到指定秒数，含同步开销的测量时间须小于指定秒数的 105%。失败、跳过、异常响应、竞态报告、持久状态不符或输入改变均退出非零。
- 每窗检查两个 boot 均有实际热键，成员、版本和写权未漂移。存储指标包括冷键、检查读取和后台任务，Redis 计连接池请求，etcd 计 Range 和 Txn。Mongo 按本次独立库的命令数统计。连接数由三个客户端的实际拨号与关闭统计。
- 各端预热后每窗 GC 存活堆增长上限 32 MiB。Janus 协程和 FD 增长上限为 64、24，Roma 为 128、48，存储连接最多增加 16。阶梯每新增一条常驻连接，额外预算为每端 1 MiB、Janus 20 协程和 2 FD、Roma 8 协程。退场两端均按启动前基线检查，最多增加 16 MiB、12 协程、6 FD，存储连接必须清零。这些是本机回归门槛，不代表生产容量。
- 退场等待两网关排空并拒绝重连。Roma 停止服务后按主键逐一读回热房和冷房墓碑，核对所有写权释放、Redis 目录和本次 etcd 注册清零。外层 lab 退出后按输出的 lab ID 检查专属容器标签、临时目录和运行期间记录的两个原生 PID。只有外层退出 0、无残留、输入前后相同且窗口完整，才能记录通过。
