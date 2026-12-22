# 阶段 5：入口应用部署逻辑（Kotlin `Deployer`）

## 边界

- 位于第一层入口应用（Kotlin），只做部署编排，不含 UI。
- 实现位置：`entry-app/app/src/main/java/com/droidmux/entry/Deployer.kt`。
- 依赖注入：`Shell`（已建立的 ADB shell 通道）、`AccessibilityControl`（成功后关闭无障碍权限）。
  无线调试配对与实际 ADB 传输由调用方负责；`Deployer` 从拿到 shell 通道之后开始执行。
- 不依赖 Android SDK，可在 JVM 上编译与测试。

## ADB shell 命令序列

设 `q(x)` 为 POSIX 单引号转义（`'` → `'\''`）。

### 1. 路径选择

依次尝试候选目录（默认 `/data/local/tmp/.droidmux`、`${TMPDIR:-/data/local/tmp}/.droidmux`、`$HOME/.local/.droidmux`）：

```sh
d=/data/local/tmp/.droidmux; mkdir -p "$d" && test -d "$d" && test -w "$d" && test -x "$d" && printf '%s' "$d"
d=${TMPDIR:-/data/local/tmp}/.droidmux; mkdir -p "$d" && test -d "$d" && test -w "$d" && test -x "$d" && printf '%s' "$d"
d=$HOME/.local/.droidmux;   mkdir -p "$d" && test -d "$d" && test -w "$d" && test -x "$d" && printf '%s' "$d"
```

取第一个退出码 0 且输出绝对路径的候选，随后设置目录权限：

```sh
chmod 700 q(<resolved_dir>)
```

### 2. 写入 / 校验 / 赋权（逐个 artifact）

```sh
# stdin 传入二进制内容，先写临时文件并原子替换
cat > q(<dir>/.<name>.tmp) && chmod 700 q(<dir>/.<name>.tmp) && mv -f q(<dir>/.<name>.tmp) q(<dir>/<name>)

# 本地 MessageDigest 计算 SHA-256，与设备输出比对
sha256sum q(<dir>/<name>)

# 设置最终权限（默认 755，可按 artifact 指定）
chmod <mode> q(<dir>/<name>)
```

全部 artifact 写入、校验、赋权完成后才进入启动阶段。

### 3. 启动与存活检查（逐个 artifact）

```sh
nohup q(<dir>/<name>) q(<arg1>) q(<arg2>) ... >/dev/null 2>&1 & echo $!
```

解析 PID 后轮询：

```sh
kill -0 <pid>
```

最多轮询 `startWaitAttempts` 次、每次间隔 `startWaitMs` 毫秒；存活检查失败即回滚。

### 4. 关闭无障碍

全部进程存活后调用 `AccessibilityControl.disable()`。若抛出异常，按失败处理并回滚已部署内容。

### 5. 失败回滚

任意阶段失败时按顺序执行：

```sh
kill <pid...> 2>/dev/null || true
rm -f q(<tmp/deployed files...>)
rmdir q(<dir>) 2>/dev/null || true
```

目录非空时 `rmdir` 失败被忽略；`DeployResult.Failure` 记录失败阶段、消息、是否回滚成功与首个回滚错误。

## 无线调试自配对时序约束

`Deployer` 假定 ADB shell 通道已建立，但入口应用在调用前必须遵守：

1. **环境**：开发者选项与「无线调试」已开启；屏幕保持亮且解锁；入口应用在前台，避免 Doze/后台限制打断配对流程。
2. **两个不同端口**：系统配对端口（pairing port）与调试连接端口（connect port）是两个不同的临时端口，每次流程都要重新发现；**不要复用配对端口作为 shell 连接端口**。
3. **严格顺序**：
   1. 开启无线调试；
   2. 打开系统「使用配对码配对设备」弹窗；
   3. 通过无障碍读取配对端口与 6 位配对码；
   4. 在弹窗关闭/超时前完成配对；
   5. 等待配对成功确认；
   6. 再发现连接端口并建立 shell 连接；
   7. 校验 `id` 为 `uid=2000(shell)`；
   8. 调用 `Deployer.deploy(artifacts)`；
   9. 成功后立即关闭无障碍权限（失败则保留以便排障/重试）。
4. **不可并行**：配对与连接不能并行发起；配对弹窗关闭后不得继续用旧配对码重试，应重新发起整个流程。
5. **连接就绪滞后**：配对成功后连接端口可能稍晚就绪，使用短退避重试连接；超时则回到第 2 步重启流程。
6. **失败回滚**：路径、写入、校验、赋权、启动、关闭无障碍任一阶段失败都触发 `kill` + `rm -f` + `rmdir` 回滚；无障碍仅在成功路径关闭。

## ROM / SELinux 兼容性

- `/data/local/tmp` 在部分定制 ROM 上可能不可执行，因此依次回退到 `${TMPDIR:-/data/local/tmp}/.droidmux` 和 `$HOME/.local/.droidmux` 并逐一探测可写可执行目录。注意 ADB shell（uid 2000）下 `$HOME` 常为 `/`（只读），该候选在真机上通常失败并落到 TMPDIR。
- Pixel 4a 5G 真机（Android 14，uid 2000）实测：`/data/local/tmp` 可用（`mkdir -p` 成功）；`$HOME/.local/.droidmux` 因 `//.local` 只读失败。
- `nohup`/后台进程存活依赖 ROM 的后台与 SELinux 策略；需在阶段 7 真机清单中逐项验证并标注接受风险。
- 校验失败/进程立即退出会触发回滚，避免留下半部署状态。

## Android 入口应用集成（`entry-app/`）

`Deployer` 已接入最小 Android 入口工程：`MainActivity` + `EntryAccessibilityService` + `PairingCapture` + `DeployFlow`（Kadb 2.1.5 / kadb-mdns 2.1.4）。应用负责无线调试配对、建立 ADB shell、校验 `uid=2000(shell)`，随后调用 `Deployer.deploy()`；成功后通过 `AccessibilityService.disableSelf()` 关闭无障碍。该流程已在 Pixel 4a 5G / Android 12 真机端到端验证通过；详见 `docs/entry-app.md`。

`Deployer` 额外支持在 artifact args 中使用 `{dir}` 占位符，启动前替换为实际解析出的部署目录（例如 `-lock-file {dir}/agent.lock`）。
