# D2 同色房间节点替换演练

仅用于 Go Pantheon 工作区。D2-A、D2-B 使用同一份 Roma 二进制、相同的 D2 写权契约和 blue 注册域，分别持有独立的 etcd boot、Mongo 仓和 Room Runtime。运行时配置决定发起申请的 UID 区间。房间属于哪个节点由测试驱动按固定 ID 组控制。禁止引入历史写者。演练不更改服务发现、发布系统或真实流量。Janus 重绑、传输与断连见单独的网关演练。

## 重放

在父目录使用[临时实验室](../../../../verification/ownership/lab/README.md)要求的本机工具链、模块缓存和 OrbStack 镜像。依次运行以下命令。环境变量只用于当前 shell。

```sh
export PATH="$PWD/.pantheon-tools/bin:$PATH" GOCACHE=/tmp/pantheon-build-501 GOMODCACHE=/tmp/pantheon-modcache GOLANGCI_LINT_CACHE=/tmp/pantheon-lint GOTOOLCHAIN=local GOMAXPROCS=4 GOPROXY=off MISE_LOG_LEVEL=error
python3 -B roma/tools/d2lab/canary/test_run.py -v
python3 -B roma/tools/d2lab/canary/test_interrupt.py -v
python3 -B roma/tools/d2lab/canary/run.py --check
python3 -B verification/ownership/lab/run.py -- python3 -B roma/tools/d2lab/canary/run.py --short
python3 -B verification/ownership/lab/run.py -- python3 -B roma/tools/d2lab/canary/run.py
```

独立检出时设置 `PANTHEON_ROOT` 为原工作区父目录。由该目录下的 lab 直接启动独立检出的 `tools/d2lab/canary/run.py`。Roma 应用、生成代码、模块清单、fixture 和 overlay 全部来自脚本所在检出。若本检出未初始化 Fabrica 子模块，使用父目录 roma/deps 下同一 Git 引用的干净检出。构建在临时副本以 GOWORK=off、-mod=readonly 和 -race 执行。日志记录输入版本、文件摘要和本次二进制 SHA256，退出前重新核对。

离线检查包含错误副本集、默认端口、非回环地址、缺观察记录、错误 boot、版本异常和丢失业务值等反例。实跑要求 lab 身份、目录锁、回环监听器、容器归属、服务声明和副本集成员匹配。每轮使用随机空库、独立 Redis 键和 etcd 前缀。仅入口脚本负责启动测试二进制。

## 判定条件

- 短跑按 0 → 1 → 0% 切换。完整演练先以 A 创建 1 至 100 号房间。1、2–10、11–50、51–100 四组各有独立的 Runtime。首次到 10% 后注入一次操作员中止，回到 0%，再按 1、10、50、100% 重走。
- 迁移时暂停旧 Runtime 的第一次 Release。此时旧写必须返回 ErrStopped，提前接管必须指向仍持有租约的原主，邻房可读。每键按原 T、版本排空，核对 boot 和 activation 清空后才绑定新主。新主 epoch 加一，版本、业务内容、commit、digest 保持。验证旧仓 Save 拒绝，并通过临时 ownership overlay 将同版本旧令牌写直接送到生产 Mongo 条件更新，要求 ErrFenced。
- 每档最多 8 路并发给全部 100 键各追加一个唯一申请。逐个核对回复、Runtime 与 primary majority 读取的业务状态、精确令牌和凭据变化。8 秒内推进一版，Redis 目录数为 100。未迁移组在写前保持原激活与原业务值。完整演练共 800 次申请、120 次键迁移，最终每键 v9 且无持有者。
- 完整演练另用第 101 键。专用子进程确认 v2 后以 37 异常退出，跳过撤租和排空。先确认旧 boot 可见且接管被拒，随后每 250 ms 线性读取租约并检查第 100 键。自然过期观察期要求 10 至 25 秒，至少 30 次邻键对照。B 接管后拒绝旧版本相同的迟到写，继承原申请，再追加一笔，确认 v3 和释放。
- 任何阶段缺失、业务错误、竞态、超时、跳过、输入变化或回收检查失败均非零退出。Go 测试上限 150 秒。退出时核对 Mongo 临时库、Redis 目录、etcd boot 和 challenge 已清空，外层 lab 负责回收服务。异常中断按 lab README 仅检查与回收本次 ID 的资源。

## 中断

收到 TERM、HUP 或 Ctrl-C 后，演练器在下一处检查点中止。它先终止本次构建或测试的子进程组，等待输出管道关闭，再删除私有构建目录。退出码为 128 加信号编号。外层实验室负责回收本次临时实例。强制结束整个运行器或宿主失电时需单独核对残留。

三个入口都将 Go 临时构建目录限制在各自的私有目录下。`test_interrupt.py` 会实际启动三种离线构建，分别在创建编译临时文件后发送 TERM 和 HUP，核对退出码、回收结果和相邻文件。它需要上面的本机 Go 环境，无需启动数据库。
