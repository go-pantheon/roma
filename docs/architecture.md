# roma 结构

`app/player/`、`app/room/` 和 `app/broadcaster/` 分别处理玩家、房间和广播。跨服务行为需要核对调用方、状态变化与消息顺序。

协议来源在 `api/`，生成代码在 `gen/`。本地工作区通过 `go.work` 引用 `deps/` 下的三个 Fabrica 模块。请在各自的源仓库维护共享代码。

房间写入和分片交接见[大厅与房间](spaces.md)。支付和 PvP 成交边界见[结算](settlement.md)。
