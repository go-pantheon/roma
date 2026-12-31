# ADR-0051：结算自动兑现与不可变持久化证明

- **状态**：已采纳
- **范围**：`app/player`、`pkg/settlement`、`app/player/cmd/settle`

## 决策
- 由 `PANTHEON_PAYMENT_DELIVERY` 显式控制（默认关闭，仅接受未设置/`0`/`1`）。
- 仅覆盖开启后的新成交订单，**严禁回填历史订单**，不改变 `settlement_outbox.delivered`。
- `settle` 与待发队列同事务冻结订单原始奖品；兑现仅在 Player `life.Worker` 单键串行内执行。
- 预检通过后静默入包并记录单槽 `DeliveryPending`，经带 token/version 的 CAS 落盘不可变证明。
- 下一轮或换主新主核对 PG 后执行幂等 `Ack`；结果未知先重读 PG，绝不盲推进。

## 回退顺序
1. 停写排空 Player Worker 并对账待发队列。
2. 关闭 `PANTHEON_PAYMENT_DELIVERY`，保留待发队列与 Mongo 证明字段，禁新旧混用。
