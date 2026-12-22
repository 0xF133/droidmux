# 无 root 重启恢复与 L2+L3 进程整合

## 1. 无 root 自启动方案对比（Android 11+，uid 2000 agent）

| 方案 | 可行性 | 原因 / 结论 |
| :--- | :--- | :--- |
| `init.d` / `rc` 启动脚本 | 不可行 | 需要 root，无 root 设备不可写系统分区 |
| `BOOT_COMPLETED` 直接启动 agent | 不可行（直接） | 仅能启动 app-uid 进程；无法以 shell(uid 2000) 执行 `/data/local/tmp` 二进制，且 app 无 ADB shell 权限 |
| `JobScheduler` / WorkManager | 不可行（直接） | 同上，仍是 app-uid 后台执行 |
| `ADB shell` + `$HOME/.local` + `am/app_process` | 不可行（重启后） | 依赖已有 ADB shell 通道；重启后通道消失，必须先重新开启/配对无线调试 |
| **入口应用 AccessibilityService 自动化 + 持久化主机密钥** | **可行（opt-in，受设备解锁/Wi-Fi/ROM UI 影响）** | 无障碍服务在重启后仍保持启用；用户解锁后自动打开并操作系统无线调试设置，复用已配对 Kadb 主机密钥直连或重新配对，再通过 `Deployer` 启动 agent |

结论：无 root 条件下唯一可落地的“重启后恢复 shell agent”路径是入口应用 AccessibilityService 自动化；它需要屏幕解锁、Wi-Fi 已连接，并保留无障碍权限（与部署后立即关闭无障碍的隐蔽性目标存在权衡，因此做成显式 opt-in）。

## 2. L2 Agent + L3 Tunnel 单进程整合

```
supervisor（agent -supervise，单实例 flock）
  └─ agent 子进程（uid 2000）
       ├─ c2client  ←→  C2 (/ws/device, heartbeat/task/result)
       └─ tunnel.Client（可选 -tunnel-url）←→ 隧道服务端 → 公网 TCP → 本地 target
```

- Agent 新增参数：`-tunnel-url`、`-tunnel-id`、`-tunnel-token`、`-tunnel-target`（默认 `127.0.0.1:5555`）、`-tunnel-dial-timeout`，支持环境变量 `DROIDMUX_TUNNEL_URL/ID/TOKEN/TARGET`。
- tunnel 配置为空时行为与之前完全一致；配置非空时与 `c2client` 共用同一个 `context` 并发运行，任一返回致命错误即取消另一侧并退出进程，由现有 `-supervise` 统一按退避重启。
- strict 模式下若配置了 tunnel，要求 `wss://` 与 `-tunnel-token`。
- 入口应用新增可选隧道配置（Tunnel URL/ID/Token/Target），部署时仅在填写时追加对应参数；APK 仍只内置一个 arm64 agent 二进制。
- 独立 `agent/cmd/tunnel` 二进制保留用于独立部署/兼容；`scripts/e2e.sh` 已验证同进程同时提供 C2 `shell` 与隧道转发，且 supervisor 重启后隧道自动恢复。

## 3. 入口应用开机自动恢复流程（opt-in）

1. `MainActivity` 勾选「开机自动恢复（需保持无障碍开启）」，配置持久化到 SharedPreferences（含 C2、PSK/Token、严格模式、隧道参数）。
2. 部署成功后若开启该选项，`ServiceAccessibilityControl` **不调用 `disableSelf()`**，无障碍服务保持启用；关闭该选项则恢复部署成功即关闭无障碍。
3. 设备重启后 `BootReceiver` 收到 `BOOT_COMPLETED`，设置 `pending_recovery=1`。
4. 无障碍服务在已连接、屏幕点亮、设备已解锁（`KeyguardManager`）时启动 `RecoveryController` 后台线程：
   - 打开无线调试设置页（`TileService.ACTION_QS_TILE_PREFERENCES`，失败回退开发者选项并尝试点击「Wireless debugging/无线调试」入口）；
   - 若「Use wireless debugging」开关未开启，通过无障碍节点 clickable 父节点执行 `ACTION_CLICK`（中英文/ColorOS 文本兼容）；
   - 首先尝试复用已持久化的 Kadb 主机密钥直接连接（`FlowOptions.reusePairedHost`，短超时探测）——已配对过则可免配对直接部署；
   - 直连失败则点击「Pair device with pairing code」并通过既有 `PairingCapture` 读取配对码/端口完成配对部署；
   - 成功后清除 `pending_recovery` 并记录结果；失败重试 1 次后放弃，写入上次恢复状态并尝试发普通通知（Android 13+ 需通知权限；也可手动打开入口应用）。
5. 正常手动流程（未开启自动恢复）行为不变：仍由用户点击配对弹窗，部署成功后自动关闭无障碍。

### 前提与权衡

- 屏幕解锁、Wi-Fi 已连接（无线调试依赖 Wi-Fi）、无障碍服务保持开启；OEM 可能修改设置 UI/限制后台启动 Activity，恢复流程仅做固定文本/资源 id 匹配且失败即停止，不无限操作。
- 自动恢复开启时无障碍常驻（可在设置中看到）；对隐蔽性敏感的场景应保持关闭。
- 入口应用新增可选「Replay window」字段（传给 agent `-replay-window`）；手机与服务器时钟偏差较大时需与 C2 服务端同步调大（如 `1h`）或开启 NTP。真机实测 OPPO 时钟比宿主快约 23 分钟，默认 5m 导致 `message_stale` 拒收，调大后正常。

## 4. 真机验证记录（OPPO PCLM50 / Android 12 / ColorOS V12.1，无 root）

- 首次部署（手动流程）：入口应用配对并部署 agent（含隧道参数）成功，C2 在线执行 `shell id` 返回 `uid=2000(shell)`；`toybox nc` 目标端口经隧道公网转发收到数据；kill 子进程后 supervisor 自动重启子进程并重新注册 C2、隧道重连。
- 自动恢复（开启「开机自动恢复」并保持无障碍开启，`adb reboot` 后实测）：
  - 重启后无线调试开关被系统关闭；`BootReceiver` + 已连接的无障碍服务自动触发 `RecoveryController`；
  - ColorOS 无 Quick Settings tile 的 WirelessDebugging 组件，应用回退打开开发者选项页并自动滚动找到「Wireless debugging」入口；
  - 开启开关后处理 ColorOS 的 SystemUI 确认弹窗（`Allow wireless debugging on this network?`，自动勾选 Always allow 并点击 ALLOW）；
  - 通过持久化 Kadb 主机密钥探测到已配对连接（`检测到已配对主机，尝试直接连接`），跳过重新配对直接 `Deployer` 部署；
  - 结果：`last_recovery = 恢复成功`，agent + tunnel 进程启动，C2 重新在线，隧道重新注册；无障碍服务保持开启；
  - 测试后已关闭该无障碍服务（保留原有 TalkBack/ColorOS 无障碍服务）、清理手机 agent/部署目录与本地测试服务。
- ColorOS 注意：`adb shell settings put` 无 `WRITE_SECURE_SETTINGS`（需在系统 UI 手动启用/关闭无障碍）；首次开启无线调试有确认弹窗；通知权限在 Android 12 ColorOS 也会弹出。
