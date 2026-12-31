# ADR-0073：统一服号 `PANTHEON_SID` 与跨服隔离

- **状态**：已采纳
- **范围**：`roma`（Player / Room / Mercury）、`janus`、`lares`

## 决策
- 未设置 `PANTHEON_SID` 默认 `1`（兼容旧零票）；显式设置（含 `"1"`）须为规范正十进制 `int64`。
- Player 与 Room 隧道在 `ownership.TunnelProbe` 之后严格校验原始 gRPC `x-md-global-sid` 单值规范正 `int64`。
- Player 与普通 Room 仅接纳本服 `SID`（跨服返回 `PermissionDenied` 且零重定向、零写入）。
- Room 同宿公会（`mod=8`）保持同色跨 `SID` 共享，跨色拒绝。
- Player 冷载跨服正 `SID` 存档立即释放写权；热连接在持锁期间复验 `SID`，不打断既有有效会话。

## 约束
- 保持单服兼容且 `UID` 主键不变；不信任客户端自报区服覆盖服务端授权域。
