# Player 管理列表

## 启动和切换

Player 复用现有 PostgreSQL 连接池。Gate 和 Admin 的 `NewUserMongoRepo` 末参都是 `*pg.DB`。更新两个构造器后，在 Roma 根目录由生成文件负责人运行 `make wire WIRE_TARGET=./app/player/cmd/server`。

- 每个环境、颜色使用独立的 Mongo 和 PostgreSQL 数据库。目录另以 Mongo 数据库名作为 `scope`。禁止两个同名 Mongo 库共用同一套 PG 目录。
- Mongo 的 `user.id` 必须唯一并能定向到单个分片，使用支持多数确认的副本集。PG 需要支持 `NOT MATERIALIZED` 的版本（12+）。新卷由 Account 先建账号表，再用独立身份运行 Player 的 `PANTHEON_SCHEMA_MODE=init` 作业，预建目录、订单和 Mongo 集合及索引。运行账号需要 public 的 USAGE 和目录表的 SELECT、INSERT、UPDATE 权限，禁止授予 DDL 权限。正常启动只核验，缺表或索引不符即拒启。初始化结果不明时保留现场，按原批次核对。
- 升级前隔离旧写入者，备份原数据并完成 D2 格式转换。保留玩家时，在开放管理列表前按下节导入历史 ID。已有玩家重登不会自动登记。回退前先停新写入者，禁止混写。

## 查询与故障恢复

PG 每个玩家一行。首建或继续未完成的初始化时，先取得 Mongo 保留记录，再登记 ID。登记失败时按原令牌和版本尝试释放，不执行初始化保存。版本 0 的 ID 不进入列表。首次保存和改名取得 Mongo 确认后才更新名字，目录只接受更高版本。用户名以原始 UTF-8 字节精确匹配，允许重名。目录版本记录名字的确认水位，可以低于当前玩家版本。

普通消息、已有玩家激活和名字未变的检查点不访问目录。确认后的目录更新最多等待 100 毫秒，失败不改变已确认的 Mongo 保存结果。Mongo 写入未决时只由原 Store 查证，目录不重发业务写入。

列表用一次 PG 查询取得总数和按 ID 升序的分页键，每页 1 至 200 条。按 ID 从 Mongo 主节点多数读回所需模块，筛选时再次核对用户名。名字不符则本次查询报错，可在目录修复后刷新。详情始终只查 Mongo 的精确 ID。列表总数和新名字的可见性可能滞后，不能用来判定权限或玩家状态。

列表请求总预算 5 秒。每个 Player 实例最多每秒启动一次修复，单批限 8 个已登记 ID 和 500 毫秒，并发请求跳过正在运行的修复。每轮固定最高 ID，按序回读 Mongo。已知名字未变化时跳过，首次确认或名字变化时读取完整记录，校验模块后再发布。没有列表请求时暂停，进程重启从头开始。PG 不可用时列表报错，禁止回退到 Mongo 扫描。

## 重建

保留原目录的情况下，不必重建即可修复漏记的首次确认或改名。若首次切换或目录丢失，从可信的同域迁移清单或备份准备每行一个正整数的已知玩家 ID 文件 `player-ids.csv`。不要从线上 Mongo 扫描获取 ID。缺少清单和备份时无法保证完整恢复。

在隔离环境完成建表后，使用已连接目标 PG 的 psql，替换示例库名，按批导入。只登记缺失 ID，保留已有版本。

```sql
\set ON_ERROR_STOP on
\set scope 'player_blue'
BEGIN;
CREATE TEMP TABLE player_ids (id bigint CHECK (id > 0)) ON COMMIT DROP;
\copy player_ids(id) FROM 'player-ids.csv' WITH (FORMAT csv)
INSERT INTO player_directory(scope,id)
SELECT :'scope',id FROM player_ids ON CONFLICT DO NOTHING;
COMMIT;
SELECT count(*) AS registered, count(*) FILTER (WHERE version=0) AS pending
FROM player_directory WHERE scope=:'scope';
```

先在受控入口按秒调用管理端 `UserList`，传空条件对象和小页。重复上述统计，核对已确认总量、重名分页、抽样详情与迁移清单。对剩余版本 0 的 ID 逐个精确查证，未初始化或不存在的玩家应保持不可见。大量玩家恢复耗时随登记数增加，单实例每秒最多检查 8 个。确认完整后再开放列表。

## 验证

从工作区父目录加载约定 Go 环境，运行以下命令。实库测试仅使用 D2 新建的临时实验室。

```sh
go -C roma test -race -count=3 ./app/player/internal/app/user/... ./app/player/internal/core ./app/player/internal/intra/service
go -C roma test -run '^$' -bench 'Benchmark(UnchangedCheckpoint|ResidentPlayer)$' -benchmem ./app/player/internal/app/user/gate/data ./app/player/internal/core
python3 -B verification/ownership/lab/run.py -- go -C roma test -race -tags=d2lab -count=1 -timeout=90s -run '^TestPlayer.*Lab$' ./app/player/internal/intra/service
```
