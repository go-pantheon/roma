# ADR-0050：同集群多地址 etcd 注册与防漂移护栏

- **状态**：已采纳
- **范围**：`roma`（Player / Room / Broadcaster）、`lares`（Account / Notice）、`janus`（Gate）

## 决策
- 复用既有 YAML `etcd.endpoints` 配置，不新增配置模板字段。
- 未设置 `PANTHEON_ETCD_CLUSTER_ID`（Gate 为 `PANTHEON_GATE_CLUSTER_ID`）时仅允许单地址。
- 设置集群号后要求 1–16 个去重规范 `host:port`（禁回环/未指定/协议前缀）。
- `Grant` 前对全部地址做有界 `Status` 预检，任一不可达或集群号不符零写入拒启。
- 运行期与退租全程核验 `Header.ClusterId` 与端点未漂移，禁止对未知写盲目重放。

## 回退顺序
1. 排空服务并等待旧租约释放。
2. 清理残留 `/pantheon-local/pending/<node>`。
3. 切回单地址配置并取消设置集群号环境变量。
