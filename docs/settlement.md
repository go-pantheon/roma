# 订单权益与 PvP 结算

支付和 PvP 属于独立的持久化领域。房间暂存状态、客户端动画和玩家在线状态都不能确认成交。订单记录包含商品、价格和授予内容。PvP 记录包含双方、结果与各自的积分变动。一次成功写入只确认这一笔业务事实。

## 可信调用方

`app/player/cmd/settle` 供已经完成授权的服务端作业调用。每个进程从标准输入接收一个 JSON 对象。HTTP、TCP、WS 没有公开这个命令。调用者必须从已认证会话或可信订单取 UID，从已结束的权威对局取结果，禁止把玩家提交的原始 JSON 直接送入进程。运维只向指定后端授予数据库和商店配置权限。命令不持有玩家连接。

在 Roma 目录编译。使用 Player 的配置文件，PostgreSQL 连接串内的库名必须与 data.postgresql.database 一致。以下示例只用于独立测试库，第一条业务命令会写入一笔测试结算。

```sh
go build -o bin/settle ./app/player/cmd/settle
printf '%s\n' '{"match_id":7,"player_a":17,"player_b":82,"winner":17,"points":20}' |
  bin/settle -conf /path/to/isolated-test-config settle
printf '%s\n' '{"match_id":7}' | bin/settle -conf /path/to/isolated-test-config match
```

| 操作 | 必需输入 | 成功含义 |
| --- | --- | --- |
| purchase | uid、store、transaction、product、receipt | 已验证指定交易，已按商店和交易号存入唯一权益，回读一致 |
| entitlement | uid、store、transaction | 返回该用户原始权益，不重新验票或发放 |
| settle | match_id、player_a、player_b、winner、points | 该局有唯一结算，赢家和双方积分变动与输入一致 |
| match | match_id | 读取原始结算 |

winner 必须显式提供，0 表示平局。points 为正整数。商店名取 AppleAppStore 或 GooglePlay。product 为服务端商品表中的整数 ID。receipt 为 Apple 票据字符串或包含 Google 签名购买信息的 JSON 字符串。仅生产配置可验生产票据。请通过受控进程管道传入，避免将票据放进命令行、环境变量或日志。

同一张 Apple 票据可以对应多笔交易。一次 purchase 只允许确认指定的一笔。权益与订单一起保存，禁止管理接口直接改写已确认权益。读取原始权益不依赖当前商品表。更改商品配置后，已持久化的原单仍按旧内容生效。对同一键更改玩家、商品或结算结果会收到冲突。

## 失败恢复

输入上限 1 MiB。重复键、缺失关键字段、额外字段和尾随对象都会被拒绝。成功以退出码 0 和有效 JSON 为准。提交超时、断线、回执丢失时使用原键调用只读操作确认，禁止生成新键重试。不能确认结果时由调用方保留待核对任务。若已有重复历史交易，唯一索引创建将失败，需先依据原始业务凭证核对。部署前在隔离库运行建表与唯一约束检查。

PostgreSQL 是订单与终局结果的事实来源。当前交付包含权益凭证和两方积分变化记录。未对接商店真实账户、外部退款、库存兑现或跨两个独立钱包的原子转账。下游消费时必须把业务键和消费结果保存在同一原子写入范围内，读取一次结果不代表应该重复发奖。

## 测试

使用空的临时 PostgreSQL，库名必须是 roma_settlement_test。将测试连接串放入 ROMA_SETTLEMENT_TEST_DSN 后运行以下命令。集成模式缺少该变量时直接失败。

```sh
go test -tags=integration -race -count=1 -v ./app/player/cmd/settle ./app/player/internal/app/recharge/gate/{data,domain} ./pkg/settlement
```
