# 第三层：反向隧道（`internal/tunnel`）

## 1. 职责与边界

- 只负责端口转发：设备侧 `Client` 主动外联隧道服务端 `Server`，把服务端公有 TCP 连接转发到设备本地目标（如 ADB 守护端口 `127.0.0.1:5555`）。
- 多隧道路由：服务端支持按 `tunnel_id` 配置多条路由，每条路由拥有独立公网端口与可选 token；`ServerConfig.Tunnels` 或命令行重复 `-route id=<id>,public=<host:port>[,token=<token>]`。

多路由示例：

```bash
./tunnel-server -http :8081 \
  -route id=adb-phone1,public=127.0.0.1:15555,token=secret1 \
  -route id=adb-phone2,public=127.0.0.1:15556,token=secret2
```
- 不承载 C2 业务逻辑，也不依赖 `c2client` 或 `protocol/` 消息格式；可整体替换为 FRP 等实现。
- 与 L2 守护进程通过本地端口/文件交接；与 L4 C2 控制器通过隧道注册握手解耦。

## 2. 隧道注册握手（WebSocket Text JSON）

端点：`GET /ws/tunnel`（WebSocket upgrade）。

1. Client → Server 第一条 TextMessage（当前客户端发送 `version:2`）：

```json
{"version":2,"tunnel_id":"adb-dev1","token":"shared-secret"}
```

2. Server → Client 第一条 TextMessage（`version` 为协商结果）：

```json
{"version":2,"ok":true}
```

服务端同时接受 `version:1`（无流控的旧行为）与 `version:2`（流控），并以 `HelloAck.Version` 返回协商版本；客户端拒绝低于 1 或高于自身支持的版本。校验失败返回 `{"version":<协商或当前版本>,"ok":false,"error":"..."}` 并关闭连接：

| 错误 | 条件 |
|---|---|
| `unsupported version` | `version < 1` 或 `version > 2` |
| `tunnel_id mismatch` | 服务端配置了 `TunnelID` 且不匹配 |
| `unauthorized` | 路由或服务端配置了 `Token` 且不匹配 |
| `unknown tunnel_id` | 多路由模式下找不到匹配的 `tunnel_id` |

每条路由同时只保留一个活跃隧道连接；同一 tunnel_id 的新连接握手成功会关闭旧连接及其所有 stream。

## 3. 二进制帧协议

握手成功后，每条 WS BinaryMessage 承载一帧：

```
+--------+------------------+-------------------+
| type   | stream_id (BE32) | payload           |
| 1 byte | 4 bytes          | 0..1 MiB          |
+--------+------------------+-------------------+
```

| type | 名称 | 方向 | 含义 |
|---|---|---|---|
| 1 | `OPEN` | Server→Client | 新公网 TCP 连接，分配 `stream_id`，payload 为空 |
| 2 | `DATA` | 双向 | 该 stream 的 TCP 字节块（客户端读缓冲 32KB） |
| 3 | `CLOSE` | 双向 | 关闭并移除该 stream |

- 非法帧（长度不足、未知 type、payload > 1 MiB）视为协议错误并断开 WS。
- v2 使用每流信用窗口与独立写 goroutine 实现流控/背压（见上）；v1 保留原有无流控行为仅作兼容。

## 4. 状态与重连

- Server：公网 TCP listener 持续 accept；无活跃隧道时立即关闭新连接；有活跃隧道则登记 stream、发送 `OPEN` 并 pump 公网连接 → `DATA/CLOSE`。
- Client：收到 `OPEN` → `net.DialTimeout(TargetAddr, 默认 5s)` → 登记 stream → pump 目标连接 → `DATA/CLOSE`；收到 `DATA` 写入本地目标连接；`CLOSE`/写失败关闭 stream。
- WS 断开：任一端关闭全部 stream 与本地 TCP 连接；Client 使用 `internal/backoff` 指数退避重连（1s→2s→…→300s 封顶），连续 5 次失败进入静默降级（仅记录一次日志，仍按上限重试）。
- Keepalive：WebSocket Ping/Pong（Ping 30s，Pong 等待 60s）；读写超时触发清理与重连。
- 已知限制：仅共享/每路由令牌校验、每条路由单活跃隧道、不做半关闭（任一方向结束即双向关闭）、v2 多流共享同一 WebSocket 但通过信用窗口与有界队列避免队头阻塞；TLS 由服务端 `-tls-cert/-tls-key` 或前置反代提供。

## 5. FRP 配置模板（备选方案）

`frps.toml`（隧道服务端）：

```toml
bindPort = 7000
auth.method = "token"
auth.token = "shared-secret"

# 可选：TLS
# transport.tls.force = true
```

`frpc.toml`（设备侧）：

```toml
serverAddr = "c2.example.com"
serverPort = 7000
auth.method = "token"
auth.token = "shared-secret"

[[proxies]]
name = "adb-dev1"
type = "tcp"
localIP = "127.0.0.1"
localPort = 5555
remotePort = 15555
```

## 6. 自研 vs FRP 对比

| 维度 | 自研 `internal/tunnel` | FRP |
|---|---|---|
| 依赖与体积 | 仅复用现有 `gorilla/websocket`，随项目构建 | 需额外部署 `frps`/`frpc` 二进制（数 MB～十几 MB） |
| 多路复用 | 单 WS 连接 + 自研 OPEN/DATA/CLOSE/WINDOW 帧，v2 每流信用窗口 | 成熟多路复用与连接池 |
| TLS/认证 | 当前无 TLS，仅可选共享 token | 支持 TLS、token/OIDC 等 |
| 流控/稳定性 | v2 每流信用窗口与背压，v1 保留兼容 | 成熟流控、重连、监控、多代理路由 |
| 可观测性 | 仅 slog 日志 | dashboard/metrics/日志完善 |
| 与项目契合 | 代码可控、可嵌入、零新依赖，重连语义与项目一致 | 需额外进程与配置管理 |
| 适用场景 | 当前阶段最小闭环、实验/内嵌 | 需要成熟运维、多隧道/多端口、TLS 的生产环境 |

结论：当前阶段采用自研最小实现满足“零新依赖、体积可控、可嵌入”，已支持多路由/多公网端口；当需要更强认证、成熟流控与可视化监控时，可直接替换 `internal/tunnel` 为 FRP 方案。
