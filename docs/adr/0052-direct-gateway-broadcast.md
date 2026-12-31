# ADR-0052：受信内网 gRPC 直连公开公告广播

- **状态**：已采纳
- **范围**：`app/broadcaster`、`pkg/downlink`、`janus` `PushService`

## 决策
- 默认未设置 `PANTHEON_BROADCAST_GATES` 与 `PANTHEON_BROADCAST_DISCOVERY` 时沿用 Redis 广播。
- 直连模式仅放行冻结公开公告（`mod=7, seq=1, obj=0, data_version=0`，`1..1024` 字节 UTF-8 无控制字符）。
- 仅经授权 gRPC `Broadcast` 直连调用 Janus `PushService.Push`；HTTP `POST /broadcast` 返回 501。
- 禁用重试与代理，单网关有界超时，每网关返回六态回执（`queued`/`empty`/`partial`/`failed`/`rejected`/`unknown`）。
- 部分失败不整批重发、不补发、不回落 Redis。

## 回退顺序
1. 先停 Broadcaster 直连发送（取消 `PANTHEON_BROADCAST_GATES` / `PANTHEON_BROADCAST_DISCOVERY`）。
2. 确认不再有直连请求后，再关闭 Janus 侧 `PANTHEON_GATE_BROADCAST_CALLERS`。
