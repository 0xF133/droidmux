# 架构设计：可运维交付版

本文档描述 droidmux 下一阶段的架构设计及其落地现状。设计目标是保持现有约束不变（单二进制、无 CGO、≤15 MiB、设备协议不变、安全默认不回退），补齐持久化历史、运维视图、隧道背压与交付门禁。

## 1. 约束与原则

- **单节点权威 + 接口边界**：仍是单进程单写者；持久化与查询收口到 `store.Store`，未来换 SQL/外部存储只替换实现。
- **热状态在内存，冷数据追加写**：设备在线态、活跃任务在内存；终态任务与审计写分段 JSONL；热快照只保留设备与未终态任务。
- **兼容优先**：设备侧 Fory/AES 协议零改动；REST 只加字段（保留 `tasks`/`entries`，新增 `next_cursor`/`has_more`）；隧道 v2 通过握手协商并兼容 v1。
- **最小实现**：标准库实现，不引嵌入式 DB/消息队列/新编码栈；历史查询逆序扫描分段，不做全量索引。
- **安全语义不变**：鉴权、RBAC、strict fail-closed、审计字段与脱敏规则保持；审计落盘后额外带哈希链。

## 2. 组件与依赖

```
WebUI（Svelte，无新依赖）
  REST /api/*（游标分页/过滤） + WS /ws/operator（带 seq）
          │ 同源 HTTP/WS
┌─────────┴──────────────────────────────────────────────┐
│ C2 控制器（单二进制）                                     │
│  ws.Hub     连接/鉴权/重放/审计入口/事件广播(seq)          │
│  registry   设备在线态（内存）                            │
│  taskqueue  待执行/在途任务（内存，每设备串行）            │
│  store      Store 接口 ──▶ FileStore（默认实现）          │
│                ├─ state.json（热状态快照，原子替换）        │
│                ├─ tasks-NNNNNN.jsonl（终态任务历史）       │
│                └─ audit-NNNNNN.jsonl（审计，seq+哈希链）   │
└─────────┬───────────────────────────────┬───────────────┘
          │ /ws/device（不变）             │ /ws/tunnel（v2 可选流控）
   Agent + 内置隧道（不变）          L3 隧道服务端（每流信用窗口）
```

依赖方向：`protocol`、`internal/*` 为底层；`registry`、`taskqueue`、`store` 互不依赖；`ws` 编排三者；`cmd/server` 只做装配与 flag。

## 3. 持久化（`server/internal/store`）

```go
type Store interface {
    LoadSnapshot() (Snapshot, error)
    SaveSnapshot(Snapshot) error
    AppendTask(taskqueue.Task) error
    AppendAudit(AuditRecord) error
    QueryTasks(TaskQuery) (TaskPage, error)
    QueryAudit(AuditQuery) (AuditPage, error)
    Close() error
}
```

- **热快照**：`Snapshot{Version:2, Devices, Tasks}`，仅含设备与未终态任务（pending / dispatched / in-flight timed_out）。原子写：临时文件 → fsync → rename → fsync 目录；每 2s 与退出时保存，变更去抖。
- **任务历史**：`tasks-*.jsonl`，每行 `{"seq":N,"ts":...,"data":<Task>}`。仅在任务不可逆终态时写入一次（completed / failed / cancelled / 释放后的 timed_out）；写者合并 fsync（200ms 周期）。
- **审计历史**：`audit-*.jsonl`，记录 `seq / prev_hash / hash`（sha256 链），每次写入立即 fsync；启动时校验链，断链仅告警不阻断。
- **恢复与迁移**：旧版无/低版本快照在首次加载时把终态任务转写进历史并保存 v2；若快照中的“活跃任务”已在历史日志中（快照滞后导致），以历史为准丢弃，避免重启后重复执行；崩溃留下的尾部半行在启动时截断，损坏行忽略并告警。
- **保留**：按大小（默认 8 MiB）滚动分段，按数量（默认 5 段）清理；保留期外数据不可查。
- **配置**：`-state-file` 为空时禁用持久化（仅内存窗口）；`-history-dir` 默认取 state 文件目录；`-history-max-bytes`、`-history-keep` 可调；strict 不新增强制项。

## 4. 任务生命周期与历史

- `taskqueue` 仍为纯内存每设备串行队列；`ws.Hub` 在所有终态迁移点调用 `store.AppendTask`（结果完成/失败、取消、超时释放、超时后迟到结果、断连释放 timed_out、启动迁移），再做事件广播。
- 超时（`timed_out`）任务仍保留在设备槽位直至迟到结果/宽限释放；释放后记录一次历史，避免重复记录。
- REST 列表在首页前置当前活跃任务（按更新时间倒序），随后是历史分页（按 journal `seq` 倒序）；游标为不透明 `base64url(seq)`。

## 5. REST 增量

- `GET /api/tasks`：新增 `status`、`task_type`、`from`、`to`、`cursor`；`from/to` 接受 RFC3339 或 Unix 秒；响应保留 `tasks`，新增 `next_cursor`、`has_more`。历史查询按完成时间（未完成按创建时间）过滤。
- `GET /api/audit`：新增 `actor`、`action`、`device_id`、`from`、`to`、`cursor`；响应保留 `entries`，新增游标字段；仍为 admin only。
- `GET /api/tasks/{id}` 与取消接口在内存未命中时回退查询历史（终态返回 409）。非法游标返回 400。
- `DELETE /api/tasks?device_id=`（仅 admin）：压缩重写任务日志并清理对应设备（缺省全部）的终态历史，保留活跃/在途任务与单调 `seq`；同时清理内存队列中的终态记录、广播 `task_history_cleared` 并审计 `task_history_clear`。
- 权限映射、错误结构、单设备/群发/取消接口不变；审计记录新增 `seq/prev_hash/hash` 字段。

## 6. Operator 事件序列

- `OperatorEvent` 新增 `seq`（Hub 广播锁内单调递增）；连接建立时的 `snapshot` 携带当前 `seq`。
- WebUI 检测 `seq` 不连续时调用 REST 重新拉取设备与任务页对齐；慢客户端仍被断开并按退避重连、重连后重新快照。
- 事件流不落盘，内存有界即可。

## 7. WebUI

- 结构：`lib/api.js`（REST+游标）、`lib/format.js`、`App.svelte`（连接/鉴权/设备/标签页）、`components/DeviceList.svelte`、`components/TaskPanel.svelte`（下发/取消/任务历史过滤与分页）、`components/AuditPanel.svelte`（审计过滤与分页，403 提示）。
- 无 UI 库、无路由库、无新运行时依赖；产物约 37 KB（JS gzip 约 12 KB），远低于 300 KB / 100 KB 预算。
- 文件面板与终端面板见下文 §7.1 / §8.1。

## 7.1 文件管理（无协议变更）

- Agent 任务类型：`file_list`（绝对路径列目录，目录优先/名称排序，默认 200 上限 500，`truncated`）、`file_delete`（文件/软链/空目录；`recursive` 才递归，拒绝删除根目录）；复用 `file_get` / `file_put`。能力经 `Registry.Types()` 自动上报。
- Server 同步等待器 `Hub.SubmitTaskWait`：校验设备在线与能力后入队并等待终态；请求取消/超时内部取消任务并清理 waiter，任务仍进入历史与事件流。
- REST（`ws/files.go`，`Cache-Control: no-store`）：
  - `GET /api/devices/{id}/files?path=&limit=`（permRead）列目录；
  - `GET /api/devices/{id}/files/content?path=&offset=&limit=`（permRead）原始字节分块下载，响应头 `X-DroidMux-Size/Offset/EOF/SHA256`；
  - `PUT /api/devices/{id}/files/content?path=&append=&mode=&create_dir=`（permTask）原始字节分块上传；
  - `DELETE /api/devices/{id}/files?path=&recursive=`（permTask）删除。
  - 单块上限 512 KiB（base64 后仍低于设备 WS 1 MiB 帧上限）；agent 错误码映射 400/404/409/413/502/504；失败尝试也记审计（`file_list/file_download/file_upload/file_delete`，只记路径/大小，不记内容）。
- WebUI `FilesPanel.svelte`：路径输入/面包屑、目录列表、分块下载/上传（512 KiB）、文本预览（64 KiB）、删除确认；`apiRaw/readError` 支持原始字节与鉴权头。

## 8. 隧道 v2（`internal/tunnel`）

- 子协议协商：Client `Hello.Version=2`；Server 接受 1/2 并在 `HelloAck.Version` 返回协商结果；v1 保留无流控行为。
- 帧格式不变（5 字节头），新增 `WINDOW(4)`，payload 为 4 字节大端信用增量；单 DATA 帧 ≤ 64 KiB。
- 每流每方向信用窗口默认 256 KiB：发送方持有信用才能发 DATA；接收方写入本地 socket 后回 WINDOW；信用耗尽暂停读本地，形成端到端背压。
- 连接内独立写 goroutine（控制帧优先、有界队列轮转数据）；每流独立本地写 goroutine 与有界入站队列，WS 读循环不再直接写本地 socket，慢流不阻塞其他流；上限 256 流/会话；超窗 DATA 关闭该流；半关闭不实现。
- 测试覆盖：v1 互操作、>窗口大流量回环、慢消费者隔离、窗口编解码、关闭后恢复。

## 8.1 交互终端

- 协议扩展（`protocol/protocol.fdl`，加法式、能力协商）：`SESSION_OPEN(6)`、`SESSION_DATA(7)`、`SESSION_CLOSE(8)` 及对应 payload；`CurrentVersion` 不变，旧对端将未知类型视为可忽略；仅对声明 `terminal` 能力的设备发送会话帧。
- Agent（`agent/internal/terminal`）：会话与任务队列解耦，默认每连接最多 1 个会话；纯 Go 打开 `/dev/ptmx`/`/dev/pts/N` 启动 shell（失败回退管道）；输出 ≤16 KiB 分块经 `connWriter` 发送，输入经有界队列写入；关闭时 SIGTERM→500ms SIGKILL 进程组；WS 断开清理全部会话，不恢复旧会话；不记录输入输出内容。
- Server（`ws/terminal.go`）：新端点 `GET /ws/operator/terminal?device_id=&token=&cols=&rows=`，新增 `permTerminal`（operator/admin，viewer 403）；同源校验；每设备同时 1 个会话；二进制帧双向桥接 `SESSION_DATA`，同源 operator 写超时/发送队列满则主动关闭；空闲超时 `-terminal-idle-timeout`（默认 10m，0 禁用）；设备断开/会话关闭发送 Close 帧并清理；审计 `terminal_open/terminal_close`（含 session、原因、收发字节数，不含内容）。
- WebUI `TerminalPanel.svelte` + `lib/terminal.js`：轻量 ANSI 渲染（CR/LF/BS、基础 CSI 清行清屏/光标移动、SGR 16 色、5000 行环形滚动，最多渲染尾部 2000 行），隐藏输入框承接 IME/粘贴/按键映射（Ctrl-C/D、方向键、Tab 等）；不引入 xterm.js。

## 9. 交付与门禁

- `scripts/verify.sh` 是唯一门禁入口：gofmt → go vet → `go test -race` → e2e → `make size-check` → WebUI 体积/sourcemap 检查 →（`--android`）Gradle 单测与 Debug/Release APK 构建。
- `.github/workflows/ci.yml`：`go`（调用 verify.sh 并上传服务端二进制）、`web`（构建并校验提交的 dist 与体积）、`entry-app`（单测与 APK 构建）；不注入签名密钥。
- 版本：`Makefile` 用 `git describe --always --dirty` 经 `-ldflags -X main.version` 注入 server/agent/tunnel 的 `-version`；入口应用 `versionName` 读取 `DROIDMUX_VERSION`。
- APK 签名：Gradle 从 `DROIDMUX_SIGNING_PROPERTIES` 或 `entry-app/signing.properties` 读取 keystore 信息（字段 `storeFile/storePassword/keyAlias/keyPassword`，已 gitignore）；缺失时仅产出未签名 Release。
- 体积基线：`scripts/size-baseline.txt` 记录 server/WebUI 当前字节数供比较；硬门禁维持 15 MiB 与 WebUI 预算。

## 10. 演进留口（未实施）

- 外部存储：实现同一 `store.Store` 接口即可替换 FileStore。
- 多节点：当前 Hub 持有设备连接、registry/taskqueue 假设单写者；未来需要设备归属租约、共享状态与跨节点事件分发，单独设计。
- 死信/重试：可基于任务历史扩展策略，不建独立 Broker。
- 通知降级多机型兼容：单独立项。

## 11. 验证

```bash
./scripts/verify.sh              # gofmt/vet/test -race/e2e/size/WebUI
./scripts/verify.sh --android    # 追加 Gradle 单测与 APK 构建
```

覆盖：store 单测（分页/过滤/审计哈希链/滚动保留/截断尾行/快照迁移/陈旧快照去重）、ws 单测（事件 seq、历史与审计跨 Hub 重建可查）、tunnel 单测（v1 互操作、流控、慢流隔离）、e2e（全链路 + 服务端重启后历史/审计分页过滤）。
