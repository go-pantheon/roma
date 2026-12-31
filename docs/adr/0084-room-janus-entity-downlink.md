# ADR-0084：Room → Janus 带写权实体下行通道

- 状态：已采纳（R84 设计基线）
- 适用仓库：`roma` / `janus`

## 背景

公会消息与成员状态变更属于**受写权保护的实体事件**。既有的 Redis 公开发布广播（`mod=7, seq=1`）不携带实体代际与版本水位，无法防止失权旧主（stale owner）在网络抖动或切主后迟到推送旧消息污染新状态，也不适合作为私密/成员可见消息的下行载体。

## 决策

1. **独立契约（不复用无写权 Redis 公开广播）**：Room 仅在单键 CAS `Save` 成功且 `Binding.Valid()` 复核通过后，生成携带写权凭据的下行事件 `DownlinkEvent`：
   - `guild_id`（实体 `_id`）
   - `epoch`（`ownership.Token.Epoch`，单调递增）
   - `boot_id`（`ownership.Token.BootID`）
   - `version`（提交后的实体快照版本，同 `epoch` 内单调递增）
   - `target_uids`（授权接收的当前成员 `UID` 集合，非成员绝不投递）
   - `seq` + `payload`（Protobuf 编码）
2. **接收侧单调水位围栏（`DownlinkFence`）**：网关/接收端按 `guild_id` 维护 `(last_epoch, last_version)` 水位：
   - `epoch < last_epoch`：直接拒绝（失权旧主迟到事件）；
   - `epoch == last_epoch && version <= last_version`：直接拒绝（重复或倒序事件）；
   - 仅当 `(epoch, version)` 严格前进时更新水位并经 `PushGuarded` 投递给已鉴权且属于 `target_uids` 的活跃会话。
3. **有界可靠降级**：下行投递失败不回滚已提交的实体状态，也不阻塞 actor；客户端重连或主动拉取 `SeqV2ListMessages`（`212`）即可从权威持久化快照补齐最新消息。

## 后果

- 公会消息具备可重读持久化真源与防旧主倒灌围栏，且与公开公告广播完全隔离。
- 未来接入在线直推网关池时，只需实现 `guild.DownlinkPublisher` 并在接收端复用 `DownlinkFence`。
