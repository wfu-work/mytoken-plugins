# 网关插件的版本化能力

插件在 `manifest.json` 中声明 `capabilities` 和 `hook_stages`。能力名末尾的版本号表示接口主版本。宿主只选择已启用、运行中且已获对应权限的插件。声明能力不会新增权限。

| 能力 | 需要的权限 | 插件实现 |
| --- | --- | --- |
| `oauth.pool-groups.v1` | `provider.adapter` | Provider 实现 `sidecar.OAuthPoolGroupReader`。宿主调用只读 RPC `provider.oauth_pool_groups.v1`，只接收分组标识、名称、描述、色调和账号数。 |
| `provider.quota.v1` | `http.route` | 提供 `GET /summary` 和 `POST /refresh?account_id=...`。提供商卡片通过摘要的来源 ID 定位同一插件的 `overview` 页面并去掉重复徽标。凭据同步和探测仍由原官方额度插件处理。 |
| `provider.model-badge.v1` | `ui.slot` | 提供商绑定的插件通过 SDUI 行徽标显示模型数和探测延迟。当前行实际收到该插件的徽标时，宿主省略同类信息。 |
| `settlement.replay.v1` | `gateway.hook` | 订阅 `post_settle`，按 `request_id` 去重，并在持久化成功后返回成功。 |

OAuth 和额度摘要各选一个提供方。宿主优先使用支持该版本的原官方插件，其余候选按插件 ID 升序选择。缺少分组查询能力时只显示默认组，宿主不读取插件的私有 KV。

## 结算与请求结束

额度插件的清单片段如下。

```json
{
  "capabilities": ["provider.quota.v1", "settlement.replay.v1"],
  "hook_stages": ["pre_route", "post_settle", "request_end"]
}
```

- `pre_route` 可用请求 ID 建立预占。向量化请求携带 `operation=embeddings`，不经过生成式请求和流式事件转换。
- `request_end` 用于释放预占。即使上游调度或结算失败，也应安全地处理这个事件。旧清单未声明阶段时保留原来的五个阶段，不会额外收到 `request_end`。
- `post_settle` 表示账本已经提交。它可能在请求结束后送达。启用重投后，插件返回错误或确认结果丢失都会触发后续投递。宿主仅向未确认的收件方重投。未声明重投能力的插件保留单次通知行为。
- `usage_version=1` 的 `total_tokens` 等于输入、输出、缓存读取和缓存写入之和。`reasoning_tokens` 已包含在输出中。按原事件的 `created_at` 归属统计时段，避免把延迟送达的用量计入重置后的窗口。

`sidecar.RecentSettlements` 保存最近 2048 个非空请求 ID。应将它和统计值写入同一份状态。需要更长去重周期的插件应自行保存更长的持久化索引。重投机制提供至少一次投递语义，不能保证外部副作用只发生一次。
