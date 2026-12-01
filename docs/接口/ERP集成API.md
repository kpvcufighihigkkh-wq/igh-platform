# ERP 集成 API（对外只读拉取）

> 适用版本：V5 中心服务（`igh-server`）
> 路由前缀：`/api/v1/integration/v1`
> 方向：**客户/ERP 主动来拉**。本系统不再写客户数据库。
> 旧的 `push_only` / `bidirectional.push` 代码保留但已废弃（见文末）。

## 1. 为什么改成拉取

旧方案由我们直连 ERP 的 MySQL（`fangsi` 库）写 `doffings` / `trolleys`。
问题不在实现，而在**责任边界**：客户库的表结构、凭据、变更节奏都不由我们控制，
一次字段变更就会让推送静默失败；而 ERP 侧也无法按自己的节奏补数。

新方案只提供只读 API：

- 客户用独立凭证来拉，我们只负责“数据一致、顺序稳定、可增量”；
- 拉取失败由客户自己重试，不占我们的队列；
- 两套凭证与配置完全隔离（`configs/integration/api.yaml` 与 `configs/erp/integration.yaml`）。

## 2. 启用与鉴权

### 2.1 开关

配置文件：`configs/integration/api.yaml`

```yaml
enabled: false
keys: []
```

`enabled: false` 时**整个路由组不注册**，访问返回 404（而不是 401）。
对外接口是否存在本身就应该可关闭，现场没开通时不该留下可探测的鉴权端点。

### 2.2 生成 key

```bash
go run ./cmd/apikeygen -name erp-prod -scopes meta,lots,doffings,bobbins,pallets,trolleys
```

输出明文 key **一次**，以及可直接粘贴的 YAML 片段：

```yaml
keys:
  - name: "erp-prod"
    key_sha256: "64 位 SHA-256 十六进制"
    scopes: [meta, lots, doffings, bobbins, pallets, trolleys]
    enabled: true
```

配置里只存 SHA-256 摘要。明文 key 请写入交付单/密码管理，不要留在 shell 历史或配置库。

### 2.3 请求头

二选一，**不支持 `?token=` 查询参数**（凭证进 URL 会进浏览器历史、代理日志和监控系统）：

```http
Authorization: Bearer <key>
```

或

```http
X-API-Key: <key>
```

- 校验使用常量时间比较；
- key 可单独停用（`enabled: false`），停用后返回 401；
- 日志只记 key 的 `name`，不记 token。

### 2.4 scope

按资源校验，未授予资源返回 **403**（默认拒绝）。可用 scope：

`meta` / `lots` / `doffings` / `bobbins` / `pallets` / `trolleys`

## 3. 统一响应

成功：

```json
{
  "code": 0,
  "message": "ok",
  "data": {
    "items": [],
    "next_cursor": "",
    "has_more": false,
    "server_time": "2026-11-30 10:00:00 +08:00"
  }
}
```

失败（HTTP 状态码与 `code` 一致）：

```json
{ "code": 400, "message": "invalid cursor: ..." }
```

| HTTP | code | 含义 |
|---|---|---|
| 200 | 0 | 成功 |
| 400 | 400 | `since` / `cursor` / `limit` / `page` 参数非法 |
| 401 | 401 | 无 key、key 错误、key 已停用、query 传 token |
| 403 | 403 | key 有效但 scope 不含该资源 |
| 404 | 404 | 集成 API 未启用（路由未注册） |
| 500 | 500 | 服务端查询失败 |

## 4. 时间与空值

- 所有时间统一输出 `2006-01-02 15:04:05 -07:00`，固定东八区：`2026-11-30 10:00:00 +08:00`。
- `product_date` 是生产日期，同样按上述格式输出（当天 `00:00:00`）。
- 空值输出 `null`（例如未上垛丝饼的 `pallet_code`、无结束时间的 `end_time`），不是空串。
- `since` 同时接受上述格式与 RFC3339；不带时区的写法按东八区解释。

## 5. 增量、游标与分页

### 5.1 水位字段

| 资源 | 水位 | 方式 |
|---|---|---|
| `lots` | `updated_at` | 游标增量 |
| `bobbins` | `updated_at` | 游标增量 |
| `doffings` | `created_at` | 游标增量（当前只插入、无状态流转） |
| `pallets` | `created_at` | 游标增量（当前只插入、无状态流转） |
| `trolleys` | 无 | **快照** |

> `doffings` / `pallets` 用 `created_at` 是已核对的现状。若后续新增“更新已落库记录”
> 的代码路径，必须改回 `updated_at`，否则这些更新不会出现在增量里。

### 5.2 两种起点

- `since=<时间>`：**含边界**（`>=`）。用于“从某个时刻起重抽”，边界那条能再次拿到，
  方便客户确认没有漏记录。
- `cursor=<next_cursor>`：**严格大于**（`>`）。翻页专用，不会重复返回上一页最后一行。

游标是 `base64url(JSON{watermark,id})`，对客户不透明；排序固定 `(watermark, id) ASC`。
只按时间排序会漏数据：同一时刻写入多条时，翻页边界会整体跳过并列值，所以必须带 `id`。

同时传 `since` 与 `cursor` 时以 `cursor` 为准。

### 5.3 limit

- 缺省 `200`，上限 `500`；`limit > 500` 自动钳到 500，`limit <= 0` 取 200。
- 页大小超过实际剩余时 `has_more=false`，`next_cursor` 仍是本页最后一条的位置，可留作水位。

### 5.4 过滤

| 资源 | 过滤参数 |
|---|---|
| `lots` | `status` |
| `doffings` | `lot_code` |
| `bobbins` | `lot_code`、`status` |
| `pallets` | `lot_code` |
| `trolleys` | `lot_code`（快照分页：`page`、`page_size`，`page_size ≤ 200`） |

> 中途改变过滤条件时，请同时重置 `cursor`：游标记录的是上一组条件下的位置，
> 换了条件后继续用会跳过本应返回的数据。

### 5.5 翻页示例

```bash
BASE=http://<中心IP>:8101/api/v1/integration/v1
KEY=<明文key>

# 第一页
curl -s "$BASE/bobbins?limit=200" -H "Authorization: Bearer $KEY"

# 后续页：把上一页的 next_cursor 原样带上
curl -s "$BASE/bobbins?limit=200&cursor=<next_cursor>" -H "Authorization: Bearer $KEY"

# 断点续拉：用上次成功处理的最后一条时间重抽（含边界，可安全重复）
curl -s "$BASE/bobbins?since=2026-11-30%2010:00:00%20+08:00" -H "Authorization: Bearer $KEY"
```

## 6. 资源与字段

### 6.1 `GET /meta`

资源清单、水位字段、时间格式、limit 上限、当前 `server_time`。建议客户启动时先拉一次。

```json
{
  "code": 0,
  "message": "ok",
  "data": {
    "resources": [
      { "name": "lots", "watermark": "updated_at", "incremental": true, "cursor": true, "filters": ["status"] },
      { "name": "doffings", "watermark": "created_at", "incremental": true, "cursor": true, "filters": ["lot_code"] },
      { "name": "bobbins", "watermark": "updated_at", "incremental": true, "cursor": true, "filters": ["lot_code", "status"] },
      { "name": "pallets", "watermark": "created_at", "incremental": true, "cursor": true, "filters": ["lot_code"] },
      { "name": "trolleys", "watermark": "", "incremental": false, "cursor": false, "snapshot": true, "filters": ["lot_code"] }
    ],
    "time_format": "2006-01-02 15:04:05 -07:00",
    "timezone": "+08:00",
    "limit_default": 200,
    "max_limit": 500,
    "server_time": "2026-11-30 10:00:00 +08:00"
  }
}
```

### 6.2 `GET /lots`

`status` 可选。字段：

| 字段 | 说明 |
|---|---|
| `code` | 批号（业务主键） |
| `name` | 批次名称 |
| `specification` | 规格 |
| `product_type` | 品种 |
| `status` | 批次状态 |
| `created_at` / `updated_at` | 时间 |

### 6.3 `GET /doffings`

`lot_code` 可选。字段：

| 字段 | 说明 |
|---|---|
| `doffing_key` | **ERP 幂等键**，见 §7 |
| `lot_code` | 批号，关联缺失时为 `null` |
| `line_code` | 产线编码，关联缺失时为 `null` |
| `winder_name` | 机位名，如 `winder-L01/W3/left` |
| `doff_no` | 落筒号（会循环，不能单独作键） |
| `end_time` | 落筒完成时刻，可能为 `null` |
| `end_time_source` | `end_time` 或 `created_at`：说明幂等键里的时刻取哪个 |
| `bobbin_count` | 本次落筒锭数 |

### 6.4 `GET /bobbins`

`lot_code`、`status` 可选。字段：

| 字段 | 说明 |
|---|---|
| `code` | 丝锭编码（业务主键） |
| `lot_code` | 批号 |
| `doffing_key` | 所属落筒的幂等键，关联缺失时为 `null` |
| `place_in_winder` | 锭位 |
| `status` | 业务状态（`in_process` / `packed` …） |
| `current_position` | 当前位置（`winder` / `trolley` / `sorting` / `pallet` …） |
| `sorting_grade` / `weight_grade` / `vision_grade` / `final_grade` | 外检/称重/视觉/最终等级 |
| `weight` | 重量（kg），未称重时为 `null` |
| `pallet_code` | 所在栈板编码，未上垛时为 `null`（批量反查 `pallet_bobbins`） |
| `created_at` / `updated_at` | 时间 |

### 6.5 `GET /pallets`

`lot_code` 可选。字段：

| 字段 | 说明 |
|---|---|
| `code` | 栈板编码（业务主键） |
| `lot_code` | 批号 |
| `grade_code` | 等级 |
| `layers` | 层数 |
| `bobbin_count` | 锭数 |
| `total_weight` | 总重，可能为 `null` |
| `status` | 栈板状态 |
| `palletizer_id` | 打包机号，可能为 `null` |
| `product_date` | 生产日期，可能为 `null` |
| `label_time` | 标签打印时刻，可能为 `null` |
| `created_at` | 创建时间 |

### 6.6 `GET /trolleys`（快照）

**这不是增量事件流，是“此刻”的状态。** 剩余锭数与状态由服务端读时派生
（按丝饼 `current_position` 实时统计），无法靠 `trolleys.updated_at` 增量发现变化。
客户每次拉到的都是当前值，请按快照覆盖本地记录。

分页参数：`page`（默认 1）、`page_size`（默认/上限 200），不提供游标。

| 字段 | 说明 |
|---|---|
| `number` | 料车号 |
| `rfid` | RFID |
| `lot_code` | 批号 |
| `line_code` | 产线编码 |
| `status` | 派生状态：`empty` / `partial` / `full`（无落筒记录时保留库内状态） |
| `total_bobbins` | 应载锭数（各落筒 `bobbin_count` 之和） |
| `remain_bobbins` | 车上实际剩余锭数 |
| `loading_time` / `created_at` | 时间 |

响应额外带 `total` / `page` / `page_size`。

## 7. 幂等与重试建议

### 7.1 幂等键

| 资源 | 幂等键 |
|---|---|
| `lots` | `code` |
| `doffings` | `doffing_key` |
| `bobbins` | `code` |
| `pallets` | `code` |
| `trolleys` | `number`（快照，按当前值覆盖） |

`doffing_key = lot_code + line_code + winder_name + doff_no + end_time`，以 `|` 拼接，
时刻使用 §4 的固定格式。`end_time` 为空时用 `created_at` 兜底，并通过
`end_time_source=created_at` 如实标注。重拉同一条记录，key 不变。

### 7.2 建议的拉取流程

1. 启动时调 `/meta` 确认时间格式与资源。
2. 首次全量：从最早时间 `since` 开始，或直接不带参数按游标翻到底。
3. 每页处理后**先落库、再持久化 `next_cursor`**；崩溃后从最后成功处理的游标重来。
4. 翻页过程中不要换过滤条件；换条件时重置游标。
5. 游标过期/丢失时用 `since` 重抽（含边界，重复一条无害，靠幂等键去重）。
6. `trolleys` 按固定周期（例如 30–60 秒）拉全量覆盖，不要试图做增量。

### 7.3 错误重试

- `401/403/404`：配置或权限问题，重试无意义，应告警人工处理。
- `400`：请求写错，修正参数后重试。
- `5xx` / 网络错误：指数退避重试（建议 1s 起、翻倍、封顶 1 分钟）。
- 所有重试都必须复用**同一个游标**，不要因为失败而回退到更早的位置。

## 8. 保留期与删除不传播（重要）

本批**不做删除传播**：

- 数据被归档任务硬删除后，增量接口不会把“删除”告诉客户；
- 客户已经翻过的水位不会回头，被删记录再也拉不到；
- 因此当 `integration.enabled=true` 时，启动校验会拒绝
  `archive.enabled=true` 且 `dry_run=false` 的组合（见 `ValidateStartupGates`）。
  先用 `archive.dry_run=true` 演练，或关闭集成。

`doffings` / `bobbins` 的删除/墓碑传播留到下一批。在此之前，客户侧建议：

- 对账以“业务键存在性”为准，不要仅凭增量推断删除；
- 需要完整历史时，保留本地副本，不要依赖重新全量。

## 9. 旧推送通道（已废弃）

`push_only` 与 `bidirectional.push` 不再运行：

- 任何非 `disabled` 的 ERP 推送模式（含 `push_only`、`bidirectional`）在未显式设置
  `IGH_LEGACY_ERP_PUSH=1` 时**拒绝启动**；
- `integration.enabled=true` 与任何 ERP 推送模式互斥，启动校验直接失败；
- `pushToMySQL`、`mapping.yaml` 与相关测试保留，仅用于临时回滚；
- `/api/v1/erp/status` 与管理页会标注 `deprecated`。

退出条件：集成 API 连续稳定运行且与 ERP 对账一致后，下一大版本删除
`pushToMySQL` 与映射加载代码。**现场不要再按“需要写客户库”准备凭据与网络策略。**
