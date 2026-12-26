# D2 双网关入口切换

从 Go Pantheon 父目录运行，沿用 `verification/ownership/lab/README.md` 的本地工具和离线缓存。第一条只编译两个 race 测试程序并执行负向自检。第二条启动独立实库，结束后由 lab 清理。

```sh
export PATH="$PWD/.pantheon-tools/bin:$PATH" GOCACHE=/tmp/pantheon-build-501 GOMODCACHE=/tmp/pantheon-modcache GOLANGCI_LINT_CACHE=/tmp/pantheon-lint GOTOOLCHAIN=local GOMAXPROCS=4 GOPROXY=off MISE_LOG_LEVEL=error
python3 -B roma/tools/d2lab/ingress/run.py --self-test
python3 -B verification/ownership/lab/run.py -- python3 -B roma/tools/d2lab/ingress/run.py
```

独立检出时，将 `CHECKOUT` 设为包含工具和共享 `tools/d2lab/fixture.py` 的 Roma 检出绝对路径，仍在父目录运行。

```sh
PANTHEON_ROOT="$PWD" python3 -B verification/ownership/lab/run.py -- python3 -B "$CHECKOUT/tools/d2lab/ingress/run.py"
```

Roma 源码始终来自脚本所在仓。父目录提供 Janus、lab 和 pair 夹具。缺少子模块时仅复用父目录对应应用的同一 Git 引用。临时 Go 工作区和 overlay 在退出时删除。运行前后比对两仓 HEAD、协议和依赖引用、Go 版本、脚本与夹具 SHA-256。共享 fixture 在编译前和访问实库前核对实验室身份。请直接由 lab 启动脚本。

## 验收条件

两个 Janus 进程运行同一份 D2 二进制，各自提供 TCP 和 WS 监听器。测试按固定 UID 决定客户端在哪个入口重新登录，客户端随对应网关测试进程运行。一个独立 Roma 进程提供两个不同 boot 的 Room 端点。沿用 pair 的本机签发、受控发现、真实客户端帧、认证、Worker、gRPC 与 Mongo 副本集、etcd、Redis。未覆盖跨版本发布、外部负载均衡、Lares、客户端加密或长压。

| 阶段 | 房主 17 TCP | 成员 82 WS | 必须观测到的结果 |
| --- | --- | --- | --- |
| 初始 | A | A | 创建 72 号房、申请及审批成功，两个成员落库 |
| 灰度 | B | A | A 的 TCP Worker 清零。房主邀请 91，Mongo 版本增加 1 |
| 主动中止 | A | A | B 的 Worker 清零。回滚后邀请保留 |
| 重走 | B | A | 房主重新绑定。成员仍使用原 WS 连接和会话 |
| 全切 | B | B | A 的 Worker 清零。WS 重绑，B 的 TCP 会话不变 |

各阶段两端都必须读到正确的成员详情。邀请名单只对房主可见。逐帧检查命令摘要、回包身份与客户端路由。六条连接必须有六个不同的隧道会话，留在原入口的连接不得静默重绑。五次 Mongo 多数读的 epoch、boot 和 activation 必须一致，灰度写入后完整记录不得再变。退场检查四个监听器、Worker、Roma 排空和写权释放，复读业务状态后删除本轮数据。断言失败、超时、跳过、竞态或输入漂移均以非零状态退出。

自检覆盖误用其他实验室 ID、默认端口、非回环地址、复用旧会话、未切组意外换会话和错误 activation。实跑结束还应按日志首行的 D2 lab ID 核对本轮临时目录已消失，且按精确标签 `go-pantheon.d2.lab=<ID>` 查询的容器数为零。
