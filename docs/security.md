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
| `GET /api/devices/{id}/files`、`GET .../files/content`（列目录/下载） | ✓ | ✓ | ✓ |
| `/ws/operator`（只读事件流） | ✓ | ✓ | ✓ |
| `POST /api/devices/{id}/tasks`、`POST /api/tasks/{id}/cancel` |  | ✓ | ✓ |
| `PUT .../files/content`（上传）、`DELETE /api/devices/{id}/files`（删除） |  | ✓ | ✓ |
| `/ws/operator/terminal`（交互终端） |  | ✓ | ✓ |
| `POST /api/tasks/broadcast` |  |  | ✓ |
| `DELETE /api/tasks`（清空任务历史） |  |  | ✓ |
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

- 字段：`seq / time / actor / action / device_id / task_id / remote / detail / prev_hash / hash`；
- 记录事件：`auth_failed`、`auth_forbidden`、`device_auth_failed`、`device_register`、`device_offline`、`device_timeout`、`task_create`、`task_cancel`、`task_broadcast`、`task_history_clear`、`file_list`、`file_download`、`file_upload`、`file_delete`、`terminal_open`、`terminal_close`、`operator_connect`、`operator_disconnect`、`message_replayed`、`message_stale`；
- 文件操作审计只记录路径/偏移/字节数，不记录文件内容；终端审计只记录 session、关闭原因与收发字节数，不记录输入输出内容；失败的文件请求同样记录动作；
- 内存保留最近 500 条环形缓冲；配置 `-state-file` 时同时写入 `<history-dir>/audit-NNNNNN.jsonl`（权限 0600，目录 0700）：
  - 每条记录分配单调 `seq`，`hash = sha256(prev_hash + "\n" + JSON(record without hash))` 形成哈希链；
  - 每次审计写入立即 fsync；分段按大小/数量滚动保留；
  - 启动时校验链，断链/损坏行记录告警但不阻断启动；日志保留期外记录不可查；
- 同时以结构化 `slog`（`msg="audit"`）输出，便于外部日志采集；
- 查询接口（admin only）：`GET /api/audit`，倒序返回 `{"entries":[...],"next_cursor":"...","has_more":bool}`；支持 `actor / action / device_id / from / to / cursor / limit`（`from/to` 接受 RFC3339 或 Unix 秒）；`limit` 默认 200、上限 500；未配置持久化时回退内存缓冲。
- 审计不记录 token/PSK 明文；HTTP 接口仍依赖 RBAC，前端隐藏不构成权限控制。


## 6. 文件与终端通道安全

- 文件 REST 与终端 WS 复用现有操作员鉴权（REST Bearer；终端 WS `?token=`）与同源校验；viewer 只可列目录/下载，上传/删除/终端需要 operator/admin。
- 文件与终端帧仍走设备 WS 的 Fory + AES-256-GCM 载荷加密与重放防护（每帧独立 `msg_id`/时间戳）；agent 以 UID 2000 运行，文件接口不提供超出 shell 任务的权限边界。
- 终端会话每设备同时 1 个，空闲超时默认 10m（`-terminal-idle-timeout`），单帧输入上限 64 KiB，输出有界队列；慢 operator 会被主动断开而不是无限缓冲；会话随设备/操作员断开立即清理。
- 文件分块上限 512 KiB（受设备 WS 单帧 1 MiB 上限约束，base64 编码后仍可容纳）；路径修改仅允许绝对路径，`file_delete` 拒绝删除 `/`。
