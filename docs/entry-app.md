# L1 入口应用：无线调试配对 + 部署（Android / Kotlin）

最小 Android 工程：在无 USB 条件下完成 **无障碍读取配对码 → Kadb 无线配对 → ADB shell → Deployer 部署 agent → 自动关闭无障碍**。不承载任何 C2 逻辑，部署完成后与 L2 agent 无运行时依赖。

## 架构与职责

```
MainActivity（原生 View，配置/日志/触发）
  └─ DeployFlow（后台线程编排）
       ├─ EntryAccessibilityService ──> PairingCapture / PairingParser
       │      （读取系统配对弹窗/无线调试页文本，配对成功后 disableSelf）
       ├─ KadbMdnsAndroid（mDNS 备用端点发现）
       ├─ Kadb 2.1.5（pair / create / openShell）
       │      └─ KadbShell 适配为 Shell 接口
       └─ Deployer（路径/写入/SHA-256/权限/启动/存活检查/失败回滚）
              └─ ServiceAccessibilityControl（成功后关闭无障碍）
```

| 文件 | 职责 |
| :--- | :--- |
| `MainActivity.kt` | 配置 C2 地址/Device ID/PSK/Token/Replay window/严格模式/可选隧道/开机自动恢复、配对信息与日志；`onResume` 启动刷新、`onPause` 停止刷新并保存配置 |
| `EntryAccessibilityService.kt` | 遍历交互窗口文本（跳过自身包名窗口）；`disableSelf()` 关闭自身；`isEnabled()` 查系统设置；提供恢复流程所需的无线调试开关/配对项点击能力 |
| `PairingCapture.kt` | `Endpoint` 解析；`PairingParser` 提取 6 位配对码与 `IP:port`；`PairingCapture` 区分连接端点与配对端点 |
| `DeployFlow.kt` | 等待配对信息 → 配对 → 多候选连接 `shell` 并校验 `uid=2000(shell)` → 读取 assets 中的 arm64 agent → `Deployer` 部署 |
| `KadbShell.kt` | `Kadb.shell` / `openShell`（stdin 写二进制）适配 `Deployer.Shell` |
| `EntryApp.kt` | `KadbCert` 私钥持久化到应用私有目录 `adb_key.pem` |
| `EntryConfig.kt` / `EntryPrefs` | 持久化配置模型、校验与 SharedPreferences 读写 |
| `BootReceiver.kt` / `RecoveryController.kt` | opt-in 开机自动恢复：解锁后自动打开无线调试页、开启开关、复用已配对主机或配对部署；失败重试后写状态/通知 |
| `Deployer.kt` | 部署编排（纯 Kotlin 可单测；支持 `{dir}` 参数占位符） |

### 配对时序

1. `MainActivity` 验证配置后启动 `DeployFlow`；无手动配对信息时自动打开系统无线调试设置页（优先 Quick Settings tile 长按 Intent，回退开发者选项）。
2. 用户开启「使用无线调试」并点「使用配对码配对设备」；`EntryAccessibilityService` 从系统弹窗读取配对码与配对端口，并在无线调试页读取连接端口。
3. `PairingCapture` 区分两类端点：有配对码的窗口给出 `pairing` 端点；无线调试主页给出 `connect` 端点。
4. `DeployFlow` 以手动值 > 无障碍采集 > mDNS 的顺序解析端点；配对成功后以多候选、1s 重试（总计 30s）连接 `shell` 并校验 `uid=2000(shell)`。
5. `Deployer` 部署 `droidmux-agent`（参数含 `-supervise -url ... -lock-file {dir}/agent.lock` 等）；成功后 `ServiceAccessibilityControl.disable()` 调用 `disableSelf()`；失败保留无障碍并按阶段回滚。

## 依赖与构建

- AGP 9.4.1 内置 KGP 2.2.10 无法读取 Kadb 的 Kotlin 2.4.20 metadata，根 `build.gradle.kts` 的 `buildscript` 固定 KGP 2.4.20。
- `com.flyfishxu:kadb:2.1.5`、`com.flyfishxu:kadb-mdns:2.1.4`（JitPack 提供 `spake2-java`）、`kotlinx-coroutines-core:1.11.0`、JUnit（测试）。
- `minSdk=30`，`compileSdk=37`、`compileSdkMinor=2`（复用已有 `android-37.2`）。
- 构建时自动交叉编译 `agent/cmd/agent`（`GOOS=linux GOARCH=arm64 CGO_ENABLED=0`）并打入 assets，不向仓库提交二进制。
- Release 启用 R8 + 资源裁剪，保留 Kadb/BouncyCastle/SPAKE2/HiddenApiBypass（JCA/反射依赖）。

```bash
cd entry-app
JAVA_HOME=/usr/lib/jvm/java-21-openjdk-amd64 ./gradlew testDebugUnitTest
JAVA_HOME=/usr/lib/jvm/java-21-openjdk-amd64 ./gradlew assembleDebug
JAVA_HOME=/usr/lib/jvm/java-21-openjdk-amd64 ./gradlew assembleRelease
```

产物：

- Debug：`app/build/outputs/apk/debug/app-debug.apk`（约 20 MiB，未压缩 dex，用于开发/真机调试）
- Release：`app/build/outputs/apk/release/app-release-unsigned.apk`（约 9.9 MiB，R8 裁剪后；发布前需签名）

## 使用方式

1. `adb install -r app/build/outputs/apk/debug/app-debug.apk`，打开应用，填写 C2 地址、Device ID、可选 PSK/Token。
2. 点「1. 开启无障碍服务」并启用「DroidMux 配对读取」。
3. 点「3. 开始配对并部署」：应用自动打开无线调试页；开启无线调试并点「使用配对码配对设备」。
4. 配对弹窗期间应用完成配对、连接 shell 并部署 agent；成功后自动关闭无障碍，失败保留无障碍并回滚。

自动化可通过 Intent extras 启动：`url`、`device_id`、`psk`、`token`、`pair_code`、`pair_addr`、`connect_addr`、`auto`、`strict`、`replay_window`、`auto_recover`、`tunnel_url`、`tunnel_id`、`tunnel_token`、`tunnel_target`。勾选/传入「严格模式」时要求 `wss://` + PSK + Device Token，并向 agent 传 `-strict`。

- 隧道参数（可选）会作为 `-tunnel-url/-tunnel-id/-tunnel-token/-tunnel-target` 传给 agent，与 C2 连接同进程运行并由 supervisor 统一监督。
- `Replay window`（Intent extra `replay_window`，可选，如 `5m`/`1h`）传给 agent `-replay-window`；默认不填使用 agent 默认 5m，设备与服务器时钟偏差大时调大（需与服务端一致或服务端更宽）。
- 「开机自动恢复」开启时部署成功后保留无障碍服务；重启解锁后尝试自动开启无线调试并复用已配对主机密钥直接部署，失败则回退到配对弹窗自动化；详见 `docs/self-recovery.md`。

## 约束与已知限制

- 屏幕需解锁、Wi-Fi 已连接；配对码/端口短时有效，弹窗关闭后需重新打开。
- 配对端口与连接端口不同且每次重新发现；连接端口可能延迟出现。
- 手动填写的配对信息优先于自动采集，便于排障；重新触发流程会自动丢弃上一轮自动填充的过期字段。
- agent 参数含 PSK/Token，位于 shell 进程命令行，对同设备 shell 用户可见（与既有部署方式一致）。
- 严格模式要求 `wss://`、PSK、Device Token；PSK 支持逗号分隔多密钥以配合服务端滚动轮换（见 `docs/security.md`）。
- Release APK 经 R8 裁剪并通过外部 keystore 签名配置（`DROIDMUX_SIGNING_PROPERTIES` 或 `entry-app/signing.properties`；未配置时输出未签名包）构建；v2 签名 Release 已在 OPPO PCLM50 真机完成端到端回归。
- 部署成功后会调用 `ServiceAccessibilityControl.disable()`；若系统正在重连无障碍服务（实例暂未就绪）会先等待最多 3 秒再调用 `disableSelf()`，避免误回滚已成功启动的 agent。

## 真机验证记录

### Pixel 4a 5G / Android 12

- 成功路径：无障碍读取配对码/端点 → `Kadb.pair` → shell `uid=2000(shell)` → `/data/local/tmp/.droidmux/droidmux-agent` 部署（SHA-256、权限、锁文件）→ 无障碍自动关闭 → C2 上线并执行 `shell`/`ping` 任务。
- 监督重启：杀掉子进程后 supervisor 自动拉起新子进程并重新注册 C2。
- 二次部署：重新启用无障碍后重跑，旧自动填充配对信息未复用，新配对码/端口生效。
- 失败路径：错误配对码导致配对失败，无障碍保持开启且无残留进程/部署文件。
- 网络说明：手机 Wi-Fi 与宿主不在同一可达子网时，C2 反连可通过 USB `adb reverse` 提供通道；配对与 ADB shell 本身仍走无线 Kadb 连接。

### OPPO PCLM50 / Android 12 / ColorOS V12.1（无 root）
- 手动流程：配对、部署、C2 `shell id`（`uid=2000(shell)`）、同进程隧道转发、supervisor 重启恢复全部通过。
- **签名 Release 回归**（外部临时 keystore 签名、`apksigner verify` v2 通过、`adb install` 全新安装）：无障碍读取配对码/端点 → Kadb 配对/连接 → `Deployer` 写入/校验/启动 → 部署成功后无障碍自动关闭 → C2 在线并执行 `shell id`（`uid=2000(shell)`）/`echo` → 隧道公网端口转发到手机本地 `nc` 回显成功；杀掉 supervisor 子进程后自动拉起并重新注册；开启「开机自动恢复」后 `adb reboot`，解锁后自动重新部署，C2 与隧道恢复在线，`shell` 与隧道转发均再次验证通过。测试中暴露并修复了无障碍服务重连窗口导致 `disableSelf()` 失败并回滚已部署 agent 的问题（增加等待重试）。
- 自动恢复：`adb reboot` 后无障碍常驻触发 `RecoveryController`，自动导航 ColorOS 开发者选项至无线调试、开启开关并处理 SystemUI 授权弹窗；通过已持久化主机密钥免配对直连并成功部署，C2 与隧道恢复在线。
- 实测发现：ColorOS 无 WirelessDebugging QS tile 组件、需确认弹窗与开启通知权限；手机时钟比宿主快 23 分钟，需设置 `Replay window=1h`（或同步 NTP）避免重放窗口拒收。
