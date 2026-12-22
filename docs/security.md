# 安全加固：strict 模式 / 重放防护 / PSK 轮换 / RBAC / 审计

## 1. Strict fail-closed 模式

未开启 strict 时保持开发默认行为（缺失配置仅告警，允许明文 `ws://`/匿名）。生产部署应设置 `-strict` 或 `DROIDMUX_STRICT=1`。

| 组件 | 启动参数 | strict 强制要求 |
| :--- | :--- | :--- |
| C2 服务端 | `-strict` / `DROIDMUX_STRICT` | TLS cert/key、非空 PSK、至少一个 admin token、非空 device tokens、`replay-window > 0` |
| Agent | `-strict` / `DROIDMUX_STRICT` | `wss://` URL、非空 PSK、非空 `-device-token`、`replay-window > 0`；如启用内置 tunnel 还需 `wss://` 与 `-tunnel-token` |
| 隧道服务端 | `-strict` / `DROIDMUX_STRICT` | TLS cert/key、每条路由解析后的 token 非空 |
| 隧道客户端 | `-strict` / `DROIDMUX_STRICT` | `wss://` URL、非空 token |
| 入口应用 | 「严格模式」复选框 / `--ez strict true` | 启动前校验 `wss://` + PSK + Device Token，并向 agent 传 `-strict` |

示例：

```bash
# C2 服务端（admin + operator + viewer 角色）
./bin/droidmux-server -addr :8443 -strict \
  -tls-cert cert.pem -tls-key key.pem \
  -psk 'new-secret,old-secret' \
  -operator-token admin-token \
  -rbac-file rbac.json \
  -device-tokens-file device-tokens.json \
  -replay-window 5m

# Agent
./droidmux-agent -strict -url wss://c2.example:8443/ws/device \
  -device-id dev1 -device-token tok1 -psk 'new-secret,old-secret' \
  -replay-window 5m -supervise
```

## 2. PSK 多密钥与滚动轮换

`-psk` / `DROIDMUX_PSK` 支持逗号分隔密钥列表：**第一个非空密钥为主密钥（加密）**，其余密钥仅用于解密尝试，主密钥解密成功即接受。密钥派生与线上格式不变（`sha256("droidmux-psk-v1:" + psk)`），旧客户端兼容。

轮换步骤（不中断服务）：

1. 所有服务端/agent 配置为 `old,new`（主密钥 old，可解 new）；
2. 全部切换为 `new,old`（主密钥 new，仍可解 old）；
3. 移除 old，仅保留 `new`。

入口应用 PSK 输入框同样可填逗号分隔列表。

## 3. 重放防护

- 服务端 `-replay-window` 与 agent `-replay-window`（默认 `5m`，`0` 禁用；strict 要求 `> 0`）。
- 对每个已通过协议校验的入站信封检查 `msg_id` 与 `timestamp`：
  - `|now - timestamp| > window` → `ErrStale`；
  - 窗口内重复 `msg_id` → `ErrReplay`；
  - 违规消息被丢弃、不执行任何副作用，记录警告并写入审计（服务端）/日志（agent）。
- 内存有界：每个 guard 最多跟踪 4096 个 `msg_id`（FIFO 淘汰），不会随流量无限增长。
- 时间戳为秒级 Unix 时间，两端需保持时钟同步（建议 NTP）。若设备时钟偏差较大，可同时调大服务端与 agent 的 `-replay-window`（入口应用有 Replay window 字段）；真机实测 OPPO 时钟偏差约 23 分钟时默认 5m 会以 `ErrStale` 拒收。

## 4. RBAC（操作员/设备）

角色与权限：

| 权限 | viewer | operator | admin |
| :--- | :---: | :---: | :---: |
| `GET /api/devices`、`GET /api/tasks`、`GET /api/tasks/{id}` | ✓ | ✓ | ✓ |
| `/ws/operator`（只读事件流） | ✓ | ✓ | ✓ |
| `POST /api/devices/{id}/tasks`、`POST /api/tasks/{id}/cancel` |  | ✓ | ✓ |
| `POST /api/tasks/broadcast` |  |  | ✓ |
| `GET /api/audit` |  |  | ✓ |

配置方式：

- 兼容既有 `-operator-token`（admin）、`-viewer-token`（viewer）；
- 新增 `-rbac-file` / `DROIDMUX_RBAC_FILE`，JSON 为 `token -> role`：

```json
{
  "admin-token": "admin",
  "operator-token": "operator",
  "viewer-token": "viewer"
}
```

启动时校验角色合法性与同 token 角色冲突；令牌比较使用常量时间；审计不记录 token/PSK 明文。

## 5. 审计日志

- 服务端有界环形缓冲（500 条），字段：`time / actor / action / device_id / task_id / remote / detail`；
- 记录事件：`auth_failed`、`auth_forbidden`、`device_auth_failed`、`device_register`、`device_offline`、`device_timeout`、`task_create`、`task_cancel`、`task_broadcast`、`operator_connect`、`operator_disconnect`、`message_replayed`、`message_stale`；
- 同时以结构化 `slog`（`msg="audit"`）输出，便于外部日志采集；
- 查询接口（admin only）：`GET /api/audit?limit=200`，倒序返回 `{"entries":[...]}`，`limit` 默认 200、上限 500。
