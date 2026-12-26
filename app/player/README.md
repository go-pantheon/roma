# Player

Janus 用会话 UID 绑定玩家。Player 核对 Gate、颜色、UID、OID 和首帧后才激活。每次进程启动注册独立的 etcd boot，服务发现通过 `pantheon.boot` 广告。若其他节点仍持有写权，首帧返回 `RedirectBoot` 并结束隧道。

同一玩家的请求、回调、定时任务和保存由一个 Worker 串行处理。更换隧道只替换当前会话，旧响应不会投给新会话。断线后保留激活 15 秒，按秒检查回收条件。普通修改每 10 秒检查一次，立即保存会等待结果。这些间隔是调度参数，不能保证崩溃时最多丢失多少数据。

Mongo 的 `user.id` 必须唯一。每个隔离域使用独立数据库。新建先保留 `initializing=true`、版本 0 的记录，初始化保存成功才确认绑定。只有允许创建的请求可以继续未完成的初始化。所有保存和释放都检查完整令牌与上次确认的版本。失权后不排空业务、不写缓存、不补写。写入未决期间由 Store 查证，超过预算退役整个 boot。

切换前隔离旧写者，备份并离线转换旧文档。必须核对所有权字段、版本、SID、服务版本和各模块的 BSON 结构。模块以 protobuf oneof 字段名直接包裹内容，例如 `modules.basic.basic.name`。禁止混用旧版仅按版本写入的进程。

## 验证

在 Roma 仓根使用已准备的工作区。第一条命令通过 Go overlay 重放基线 `a7c1dea`，预期退出码 1，输出 `attempts=[101 102] version=102 sid=1 cached=102`。其余命令验证当前实现。

```sh
python3 -B app/player/internal/core/testdata/replay.py
go test -race -count=1 ./app/player/internal/core ./app/player/internal/intra/service ./pkg/universe/life
go test -run '^$' -bench '^BenchmarkResidentPlayer$' -benchmem ./app/player/internal/core
```

从工作区父目录使用隔离实验室。测试通过内存 gRPC 连接实际 Player 登录入口，使用独立 Mongo 副本集和 etcd。它在 Mongo 驱动发送前暂停旧写，验证接管后旧写匹配零条，再核对正常保存、释放、管理端读取及下一代重载。

```sh
python3 -B verification/ownership/lab/run.py -- go -C roma test -tags d2lab -race -count=1 -timeout=60s -run '^TestPlayerOwnershipLab$' -v ./app/player/internal/intra/service
```
