# 部署与加固 Checklist（阶段 7）

## 1. 构建与发布前检查

- [ ] `./scripts/verify.sh` 通过（gofmt / vet / `go test -race` / e2e / size-check / WebUI 体积；`--android` 追加 Gradle 单测与 APK 构建）
- [ ] `make release`：`web-build`（`npm ci && npm run build`）→ Go 生产构建（`CGO_ENABLED=0 -trimpath -buildvcs=false -ldflags="-s -w -buildid= -X main.version=<version>"`）→ 如已安装 UPX 则 `upx --best bin/droidmux-server`
- [ ] `make size-check`：`bin/droidmux-server` ≤ 15 MiB（15,728,640 字节），目标 ≤ 10 MiB
- [ ] `server/web/dist` 已更新并 embed；dist ≤ 300KB，JS gzip ≤ 100KB
- [ ] 记录产物 SHA-256：`sha256sum bin/droidmux-server`
- [ ] `./scripts/e2e.sh` 本地全链路通过（注册/心跳/shell/ping/错误退出/隧道 4 路并发/WebUI）
- [ ] 验证入口应用：`cd entry-app && JAVA_HOME=/usr/lib/jvm/java-21-openjdk-amd64 ./gradlew testDebugUnitTest assembleDebug assembleRelease`；产物 `app/build/outputs/apk/debug/app-debug.apk`（约 20 MiB，自动打包 arm64 agent）与 Release APK（约 9.9 MiB，R8 裁剪）
- [ ] Release 签名（可选）：在仓库外准备 properties 文件（`storeFile/storePassword/keyAlias/keyPassword`），通过 `DROIDMUX_SIGNING_PROPERTIES` 或 `entry-app/signing.properties` 提供（已 gitignore，永不入库）；未配置时产出 `app-release-unsigned.apk`；发布前用 `apksigner verify` 校验并记录 SHA-256
- [ ] 检查 `-version` 输出与构建版本一致；对比 `scripts/size-baseline.txt` 记录
- [ ] 真机入口验证（解锁屏幕 + 已连 Wi-Fi）：安装 APK → 启用无障碍 → 开启无线调试 → 配对弹窗期间完成配对 → shell `id` 为 `uid=2000(shell)` → 部署成功 → 无障碍自动关闭

## 2. 服务端部署检查

- [ ] 明确端口与监听地址：
  - C2 HTTP/HTTPS（默认 `:8080`）
  - 隧道握手 HTTP/HTTPS（`-http`，默认 `:8081`）
  - 隧道公网 TCP 转发端口（`-public`，默认 `127.0.0.1:15555`）
  - `/ws/device`、`/ws/operator`、`/ws/operator/terminal`、`/api/devices`、`/api/devices/{id}/tasks`、`/api/devices/{id}/files`、`/api/devices/{id}/files/content`（GET 下载/PUT 上传，单块 512 KiB）、`/api/tasks`（任务历史）、`/api/tasks/{id}`、`/api/tasks/broadcast`（批量下发）、`/`（WebUI）
- [ ] **启用 TLS（生产必须）**：C2 服务端与隧道服务端均支持 `-tls-cert`、`-tls-key`；两者必须同时提供，缺失会拒绝启动。
  - 客户端使用 `wss://`（agent `-url`、隧道客户端 `-url`）
  - WebUI 根据 `location.protocol` 自动切换 `wss://`
- [ ] 网络隔离：
  - `/ws/operator` 与 `/api/*` 不直接暴露公网，前置反向代理做认证/访问控制
  - 隧道公网端口限制来源 IP
  - WebSocket Origin 已收紧为同源校验（无 Origin 的非浏览器客户端允许；跨站浏览器页面被拒绝）
- [ ] 共享 token：隧道服务端使用非空 `-token`；定期轮换
- [ ] **Strict fail-closed**：生产服务端/agent/隧道所有组件启用 `-strict`（或 `DROIDMUX_STRICT=1`），校验 TLS、PSK、token、device tokens、`replay-window > 0`
- [ ] **PSK 多密钥轮换**：按 `old,new` → `new,old` → `new` 配置逗号分隔密钥列表
- [ ] **RBAC 与审计**：按需配置 `-rbac-file`（admin/operator/viewer）；确认 `GET /api/audit` 仅 admin 可访问、审计日志落盘带哈希链并接入外部采集、日志目录权限 0700/文件 0600
- [ ] **协议载荷加密**：服务端与 agent 配置相同的 `-psk`（或 `DROIDMUX_PSK` 环境变量），启用 AES-256-GCM 载荷加密（`nonce||ciphertext+tag`，信封头作为 AAD）；未配置会输出告警并回退明文（仅限开发）
- [ ] **Operator/REST 认证与角色**：服务端配置 `-operator-token`（admin，可下发/群发任务）与可选 `-viewer-token`（只读 GET/operator WS）；REST 使用 `Authorization: Bearer <token>`，`/ws/operator` 使用 `?token=<token>`，WebUI 侧栏输入 token 并保存到 localStorage；未配置会输出告警并关闭鉴权
- [ ] **每设备凭据**：配置 `-device-tokens-file`（JSON：`{"device_id":"token"}`，或 `DROIDMUX_DEVICE_TOKENS_FILE`），agent 使用对应 `-device-token`（或 `DROIDMUX_DEVICE_TOKEN`）；未配置时会输出告警并仅依赖 PSK
- [ ] **状态持久化**：配置 `-state-file`（或 `DROIDMUX_STATE_FILE`）周期与退出时原子保存热状态；`-history-dir`（默认 state 文件所在目录）存放滑动滚动的 `tasks-*.jsonl` / `audit-*.jsonl`（默认 8 MiB × 5 段，可用 `-history-max-bytes` / `-history-keep` 调整）；重启后设备恢复为离线、待处理任务保留、陈旧快照任务不重复执行，任务/审计历史可通过 `GET /api/tasks`、`GET /api/audit` 游标分页查询；`-state-file` 为空时禁用持久化
- [ ] **终端会话**：`-terminal-idle-timeout`（默认 10m，0 禁用）控制空闲终端自动关闭；终端需设备能力 `terminal`（新版 agent 默认声明），每设备同时 1 个会话，仅 operator/admin 可连接
- [ ] **多隧道路由**：多设备隧道使用 `-route id=<id>,public=<host:port>[,token=<token>]`（可重复）为每个 `tunnel_id` 配置独立公网端口，详见 `docs/tunnel.md`
- [ ] 密钥/令牌轮换：协调重启服务端与全部 agent（PSK 必须一致）；优先通过环境变量/启动脚本注入，避免写入命令历史；轮换后清除旧 token，并同步更新 `-device-tokens-file`
- [ ] 冒烟：`curl /` 返回 WebUI HTML；`/api/devices` 返回 JSON；`./scripts/e2e.sh` 通过
- [ ] 明确记录未启用应用层认证与 AES-256-GCM 载荷加密，仅在受控实验网络运行（见 §4 风险表）

## 3. 端侧部署检查（对应阶段 5 `Deployer`）

- [ ] 目标设备 Android 11+、无 root、ADB shell UID 2000
- [ ] 无线调试自配对按 `docs/entry-deployer.md` 时序：开启无线调试 → 配对弹窗打开期间完成配对 → 等待确认 → 连接端口连接 → 校验 `id` 为 `uid=2000(shell)`
- [ ] `Deployer.deploy` 路径选择（`/data/local/tmp/.droidmux` → `${TMPDIR:-/data/local/tmp}/.droidmux` → `$HOME/.local/.droidmux`）、写入、SHA-256 校验、chmod、`nohup` 启动、`kill -0` 存活检查
- [ ] agent 启动参数加 `-supervise`（崩溃自动拉起）与 `-lock-file`（单实例锁，避免重复部署双实例抢任务）
- [ ] 成功后立即执行 `AccessibilityControl.disable()`；失败时保持无障碍并按回滚清理（kill PID、`rm -f`、`rmdir`）；如开启「开机自动恢复」则保留无障碍（显式权衡）
- [ ] 可选隧道参数 `-tunnel-url/-tunnel-id/-tunnel-token/-tunnel-target` 与 C2 同进程运行；supervisor 被杀子进程后 agent 与隧道路由同时恢复
- [ ] 无 root 重启恢复验证：开启开机自动恢复并保持无障碍 → 重启 → 解锁 → 确认自动打开无线调试/直连或配对/重新部署（OPPO ColorOS 需处理无线调试确认弹窗；关闭开关后重新部署确认无障碍自动关闭）
- [ ] 时钟同步检查：设备与 C2 服务端时钟偏差应小于 replay-window；偏差大时开启 NTP 或同步调大两端 `-replay-window`（入口应用 Replay window 字段）
- [ ] 部署后验证：
  - 设备注册成功、在线、心跳更新（每设备 token 匹配）
  - `shell` 任务可执行（`id` 返回 UID 2000）
  - 单设备下发与 `/api/tasks/broadcast` 群发均可用；`GET /api/tasks` 可见历史
  - 隧道转发连通（本地 echo 或目标端口）
- [ ] 记录目标机型、ROM 版本、Android 版本与验证结果

## 4. 已知失效场景与缓解（对应 §7 风险清单）

| 场景 | 现象 / 原因 | 缓解建议 | 结论 |
| --- | --- | --- | --- |
| 厂商 ROM 后台进程限制（MIUI/HyperOS、EMUI、ColorOS 等） | 杀后台、限制自启，进程/连接被回收 | 通过 ADB shell 启动、不依赖入口 APK 进程；agent/隧道指数退避重连；引导用户手动设置自启动/后台运行；逐机型验证 | 无法程序化保证的机型标注“接受风险” |
| Doze / 省电模式抑制长连接 | 心跳延迟、WebSocket 断开、任务超时 | 指数退避（1s→…→300s）+ 静默降级；任务超时回收；引导关闭电池优化/保持充电；服务端任务队列等待重连 | Doze 下不可达标“接受风险” |
| SELinux 对非系统路径执行限制 | `/data/local/tmp` 或应用目录 exec 被拒，进程启动即退 | Deployer 候选目录回退、哈希校验、`kill -0` 存活检查、失败回滚；逐 ROM 验证 exec 策略 | 锁定策略机型标“接受风险” |
| Android 14+ 无线调试端口/配对限制 | 配对/连接端口变化、弹窗关闭即失效、连接端口延迟 | 每次重新发现端口；弹窗打开期间完成配对；配对后短退避重试连接端口；弹窗关闭即重启流程 | OEM 行为差异标“接受风险” |
| 未启用 TLS / 缺少鉴权或重放防护 | 明文传输、越权或消息重放 | 生产必须启用 `-tls-cert/-tls-key`（C2 与隧道）或 TLS 反向代理；已实现 AES-256-GCM（`-psk`）、多密钥轮换、三级 RBAC、每设备 token、重放窗口、持久化热状态 + 任务/审计历史（审计哈希链）与多隧道路由 | TLS/PSK/token/每设备 token 需强制配置（`-strict` fail-closed）；多节点/外部存储未实现，标注“后续演进” |

## 5. 回滚与清理

- [ ] 服务端：停止 `droidmux-server` / 隧道服务端进程；关闭端口；轮换 token 与证书
- [ ] 端侧：kill 部署进程；删除部署目录（`/data/local/tmp/.droidmux` 或 `$HOME/.local/.droidmux`）
- [ ] 移除测试用 `adb reverse` 映射或无线调试配对记录
- [ ] 校验无残留进程与文件
