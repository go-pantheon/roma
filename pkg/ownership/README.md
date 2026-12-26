# Roma 单键写权

每个服务进程调用一次 `Start(client, profile, service, color)`，将 `node.BootID()` 写入服务发现的 `pantheon.boot`。先关入口并排空仍有写权的任务，再执行返回的清理函数。清理函数等待续租和探测退出并尝试撤租。返回后由调用方关闭 etcd 客户端。已退役的节点不得排空业务或重新注册。

## 接入

- 业务循环就绪时调用 `ownership.Progress(node)` 启用看门狗。此后只在实际完成工作或空闲时通过同一队列的心跳中调用。首次调用后连续 12 秒无进展将退役。
- `Start` 已启动网关探测。探测端对每个可信独立来源调用 `ownership.Observe(node, source, healthy)`。成功传 true，健康来源的限时挑战失败传 false。观测源故障时停止上报。最近 5 秒内至少两个来源且全部持续失败 12 秒才触发退役。租约请求 15 秒，每 3 秒续租，按发包时刻和响应 TTL 扣 3 秒裕量计算截止。这些参数仍需按实际负载校准。
- 每个集合与节点共用一个 `NewStore(coll, keyField, node)`。Player 的 `id` 需要唯一索引，Room 用 `_id`。应用按键串行化激活、业务、保存和释放。使用普通上下文，避免把写入包在外层 Mongo 会话或事务中。
- `Acquire` 的非空初始文档必须包含 `version`。只在缺失时插入。应用核对返回的业务字段，包括创建身份与参数。遇到 `OwnedError` 按 BootID 定位原主，遇到 `ErrClosed` 只读返回的墓碑。没有所有权元数据的历史文档需先离线转换。
- `Save` 传上次确认的版本和顶层业务字段，成功才推进版本。禁止修改主键、`version`、`ownership` 或传入路径和运算符。关闭写入 `closed: true`。正常卸载按原 Token 和最终版本调用 `Release`。
- 结果不明时该键暂停，只按原凭据回读。默认单次写入最长 5 秒，独立查证预算 5 秒。查证超时退役整个节点。调用方不得重发未决写或在失权后补写。业务跨代幂等需另存长期凭据。

## 冷加载和数据转换

只有版本 0 的建档预留可以没有完整业务状态。任何正版本都要保留提交回执。业务层在发布绑定前校验接管返回的最新镜像。解码失败时，对已取得的写权按原版本执行释放，不触发登录、默认值初始化或最终保存。其他主键仍可正常工作。

离线转换时，按目标二进制注册的模块集合写出完整玩家快照。增加或移除持久模块时，同步转换已有记录。房间必须保留 `closed` 和成员、申请、邀请字段，空集合按生产编码保留。缺少关闭标记的记录必须先核对原始数据，禁止推断房间仍开放。恢复流量前，至少用正常玩家、空房和已关闭房间各做一次冷加载，并核对关闭重试和相邻主键的保存结果。

## 复跑

从工作区父目录执行。准备本机 OrbStack 镜像和原生工具的步骤见 `verification/ownership/lab/README.md`。仅通过独立实验室运行切主用例。

```sh
export PATH="$PWD/.pantheon-tools/bin:$PATH" GOCACHE=/tmp/pantheon-build-501 GOMODCACHE=/tmp/pantheon-modcache GOLANGCI_LINT_CACHE=/tmp/pantheon-lint GOTOOLCHAIN=local GOMAXPROCS=4 GOPROXY=off MISE_LOG_LEVEL=error
go -C roma test -race -count=3 ./pkg/ownership
go -C roma test -run '^$' -bench 'Benchmark(NodeValid|StoreValid|SavePreparation)$' -benchmem -count=2 ./pkg/ownership
(cd roma && golangci-lint run --build-tags=integration,d2lab ./pkg/ownership)
python3 -B verification/ownership/lab/run.py -- env D2_LAB=1 go -C roma test -race -count=1 -tags=integration,d2lab -timeout=120s -run '^TestD2Ownership$' -v ./pkg/ownership
```

两个标签同时启用时，缺少实验室环境会直接失败。写入前校验 32 位十六进制 `D2_LAB_ID`、`D2_MONGO_URI` 的副本集名和三个回环地址、`D2_ETCD_ENDPOINT` 回环地址。通过 `hello` 比对实际副本集名称与成员，切主前再次核验。只使用随机新库、随机业务键和随机注册域。

## 2026-12-26 开发验证

Go 1.27.5，darwin/arm64，GOMAXPROCS=4。实验室 `e9f2c6ea22063df64da722870a229a72` 的三成员 MongoDB 和单成员 etcd 在上述双标签 race 下通过，测试用时 19.81 秒。

| 控制与故障 | 观测结果 |
| --- | --- |
| 注册独立观察者租约，对当前挑战提交匹配报告，再调用清理函数 | 已消费报告，boot 和 challenge 键均消失 |
| 两候选读取同一初始状态后同时放行写入，分别竞争首建和接管 | 各一胜，另一方得到胜者 BootID |
| 切主前多数确认，切主后保持同一版本 1，直送旧代保存和释放 | 主端口 51975 切至 51976，两次旧写均被拒绝，邻键未变，新代可保存 |
| 驱动返回成功后丢弃首建、保存、释放、接管响应 | 四次请求只写四次。第五次释放同时阻断查证，测试将预算缩至 1 秒，节点退役，新节点取得第 3 代，关闭后可读墓碑 |
| 在客户端租约接口阻断续租和撤租，等待 etcd 真实到期，再送迟到确认 | 15.609 秒后原键消失，旧节点未复活。在候选读后、条件更新前送达旧代最后一笔写入，第 2 代继承版本 2 和最新内容 |

丢响应注入点位于驱动返回与 Store 收到结果之间。测试未模拟 Mongo 线缆断包或真实 Janus 业务流量。以上为未提交工作树的开发证据。

包级 race 连跑 3 次通过，默认与双标签 lint 均为 0 项。两轮并行基准中，Node.Valid 为 155.5–188.2 ns/op，Store.Valid 为 213.8–231.1 ns/op，均为 0 分配。4 KiB 保存准备为 9.46–10.29 µs/op，29 次分配。基准与其他检查在同一开发机并行，数值受负载影响，未计入数据库往返。
