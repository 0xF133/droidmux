package com.droidmux.entry

import android.Manifest
import android.app.Activity
import android.content.ComponentName
import android.content.Intent
import android.content.SharedPreferences
import android.content.pm.PackageManager
import android.graphics.Typeface
import android.os.Build
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.provider.Settings
import android.service.quicksettings.TileService
import android.text.InputType
import android.view.View
import android.view.WindowInsets
import android.view.WindowManager
import android.widget.Button
import android.widget.CheckBox
import android.widget.EditText
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.TextView
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale

class MainActivity : Activity() {
    private lateinit var prefs: SharedPreferences
    private lateinit var urlEdit: EditText
    private lateinit var idEdit: EditText
    private lateinit var pskEdit: EditText
    private lateinit var tokenEdit: EditText
    private lateinit var replayWindowEdit: EditText
    private lateinit var tunnelUrlEdit: EditText
    private lateinit var tunnelIdEdit: EditText
    private lateinit var tunnelTokenEdit: EditText
    private lateinit var tunnelTargetEdit: EditText
    private lateinit var pairCodeEdit: EditText
    private lateinit var pairAddrEdit: EditText
    private lateinit var connectAddrEdit: EditText
    private lateinit var statusView: TextView
    private lateinit var accessView: TextView
    private lateinit var startButton: Button
    private lateinit var strictCheck: CheckBox
    private lateinit var autoRecoverCheck: CheckBox
    private var running = false
    private var lastCode: String? = null
    private var lastPair: String? = null
    private var lastConnect: String? = null
    private var accessText = ""

    private val timeFmt = SimpleDateFormat("HH:mm:ss", Locale.US)
    private val handler = Handler(Looper.getMainLooper())
    private val poller = object : Runnable {
        override fun run() {
            if (isFinishing) return
            updateAccessStatus()
            lastCode = syncField(pairCodeEdit, PairingCapture.code, lastCode)
            lastPair = syncField(pairAddrEdit, PairingCapture.pairing?.toString(), lastPair)
            lastConnect = syncField(connectAddrEdit, PairingCapture.connect?.toString(), lastConnect)
            handler.postDelayed(this, POLL_MS)
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        prefs = getSharedPreferences("entry", MODE_PRIVATE)
        val root = buildUi()
        setContentView(root)
        applyInsets(root)
        loadPrefs()
        applyIntentExtras(intent)
        EntryPrefs.lastRecovery(this)?.takeIf { it.isNotBlank() }?.let { appendLog("上次自动恢复: $it") }
        if (intent.getBooleanExtra("auto", false)) {
            handler.postDelayed({ startFlow() }, 300)
        }
    }

    override fun onResume() {
        super.onResume()
        updateAccessStatus()
        handler.removeCallbacks(poller)
        handler.post(poller)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        applyIntentExtras(intent)
        if (intent.getBooleanExtra("auto", false)) handler.postDelayed({ startFlow() }, 300)
    }

    override fun onPause() {
        handler.removeCallbacks(poller)
        savePrefs()
        super.onPause()
    }

    override fun onDestroy() {
        handler.removeCallbacksAndMessages(null)
        super.onDestroy()
    }

    private fun dp(v: Int): Int = (v * resources.displayMetrics.density).toInt()

    private fun applyInsets(root: View) {
        val base = dp(16)
        root.setOnApplyWindowInsetsListener { v, insets ->
            val bars = insets.getInsets(WindowInsets.Type.systemBars() or WindowInsets.Type.ime())
            v.setPadding(base + bars.left, base + bars.top, base + bars.right, base + bars.bottom)
            insets
        }
    }

    private fun buildUi(): View {
        val scroll = ScrollView(this)
        val box = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        scroll.addView(box)

        fun add(v: View, top: Int = 0) {
            val lp = LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT)
            lp.topMargin = dp(top)
            box.addView(v, lp)
        }

        fun label(text: String): TextView = TextView(this).apply {
            this.text = text
            textSize = 13f
        }

        fun field(hint: String, numeric: Boolean = false): EditText = EditText(this).apply {
            this.hint = hint
            maxLines = 1
            inputType = if (numeric) InputType.TYPE_CLASS_NUMBER else InputType.TYPE_CLASS_TEXT
        }

        fun button(text: String, action: () -> Unit): Button = Button(this).apply {
            this.text = text
            setOnClickListener { action() }
        }

        add(TextView(this).apply {
            text = "DroidMux Entry"
            textSize = 22f
            setTypeface(null, Typeface.BOLD)
        })
        accessView = label("")
        add(accessView, 4)
        add(button("1. 开启无障碍服务") {
            startActivity(Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS))
        }, 8)
        add(button("2. 打开无线调试设置") { openWirelessDebugging() }, 4)

        add(label("C2 地址 (ws://host:8080/ws/device)"), 12)
        urlEdit = field("ws://192.168.1.10:8080/ws/device")
        add(urlEdit, 2)
        add(label("Device ID"), 8)
        idEdit = field("device-id")
        add(idEdit, 2)
        add(label("PSK（可选）"), 8)
        pskEdit = field("shared passphrase")
        add(pskEdit, 2)
        add(label("Device Token（可选）"), 8)
        tokenEdit = field("per-device token")
        add(tokenEdit, 2)
        add(label("Replay window（可选，如 5m / 1h）"), 4)
        replayWindowEdit = field("默认 5m；时钟偏差大时调大")
        add(replayWindowEdit, 2)
        strictCheck = CheckBox(this).apply { text = "严格模式（要求 wss:// + PSK + Token）" }
        add(strictCheck, 8)
        autoRecoverCheck = CheckBox(this).apply { text = "开机自动恢复（需保持无障碍开启）" }
        add(autoRecoverCheck, 4)

        add(TextView(this).apply {
            text = "隧道（可选，与 agent 同进程）"
            textSize = 13f
            setTypeface(null, Typeface.BOLD)
            setPadding(0, dp(14), 0, 0)
        })
        add(label("Tunnel URL (ws://host:8081/ws/tunnel)"), 4)
        tunnelUrlEdit = field("ws://192.168.1.10:8081/ws/tunnel")
        add(tunnelUrlEdit, 2)
        add(label("Tunnel ID"), 4)
        tunnelIdEdit = field("adb-device")
        add(tunnelIdEdit, 2)
        add(label("Tunnel Token"), 4)
        tunnelTokenEdit = field("shared token")
        add(tunnelTokenEdit, 2)
        add(label("Tunnel Target"), 4)
        tunnelTargetEdit = field(EntryConfig.DEFAULT_TUNNEL_TARGET)
        add(tunnelTargetEdit, 2)

        add(TextView(this).apply {
            text = "配对信息（无障碍自动读取，也可手动填写）"
            textSize = 13f
            setTypeface(null, Typeface.BOLD)
            setPadding(0, dp(14), 0, 0)
        })
        add(label("配对码"), 4)
        pairCodeEdit = field("6 位配对码", numeric = true)
        add(pairCodeEdit, 2)
        add(label("配对地址 host:port"), 4)
        pairAddrEdit = field("192.168.x.x:37000")
        add(pairAddrEdit, 2)
        add(label("连接地址 host:port"), 4)
        connectAddrEdit = field("192.168.x.x:37001")
        add(connectAddrEdit, 2)

        startButton = button("3. 开始配对并部署") { startFlow() }
        add(startButton, 12)

        add(label("日志"), 12)
        statusView = TextView(this).apply {
            typeface = Typeface.MONOSPACE
            textSize = 12f
            setTextIsSelectable(true)
        }
        add(statusView, 2)
        return scroll
    }

    private fun currentConfig() = EntryConfig(
        url = urlEdit.text.toString().trim(),
        deviceId = idEdit.text.toString().trim(),
        psk = pskEdit.text.toString().trim(),
        token = tokenEdit.text.toString().trim(),
        replayWindow = replayWindowEdit.text.toString().trim(),
        strict = strictCheck.isChecked,
        tunnelUrl = tunnelUrlEdit.text.toString().trim(),
        tunnelId = tunnelIdEdit.text.toString().trim(),
        tunnelToken = tunnelTokenEdit.text.toString().trim(),
        tunnelTarget = tunnelTargetEdit.text.toString().trim().ifEmpty { EntryConfig.DEFAULT_TUNNEL_TARGET },
        autoRecover = autoRecoverCheck.isChecked,
    )

    private fun loadPrefs() {
        val cfg = EntryPrefs.load(this)
        urlEdit.setText(cfg.url)
        idEdit.setText(cfg.deviceId)
        pskEdit.setText(cfg.psk)
        tokenEdit.setText(cfg.token)
        replayWindowEdit.setText(cfg.replayWindow)
        strictCheck.isChecked = cfg.strict
        autoRecoverCheck.isChecked = cfg.autoRecover
        tunnelUrlEdit.setText(cfg.tunnelUrl)
        tunnelIdEdit.setText(cfg.tunnelId)
        tunnelTokenEdit.setText(cfg.tunnelToken)
        tunnelTargetEdit.setText(cfg.tunnelTarget)
    }

    private fun savePrefs() {
        if (!::urlEdit.isInitialized) return
        EntryPrefs.save(this, currentConfig())
    }

    private fun applyIntentExtras(intent: Intent) {
        val extras = intent.extras ?: return
        extras.getString("url")?.let(urlEdit::setText)
        extras.getString("device_id")?.let(idEdit::setText)
        extras.getString("psk")?.let(pskEdit::setText)
        extras.getString("token")?.let(tokenEdit::setText)
        extras.getString("replay_window")?.let(replayWindowEdit::setText)
        extras.getString("pair_code")?.let(pairCodeEdit::setText)
        extras.getString("pair_addr")?.let(pairAddrEdit::setText)
        extras.getString("connect_addr")?.let(connectAddrEdit::setText)
        if (extras.containsKey("strict")) strictCheck.isChecked = extras.getBoolean("strict")
        if (extras.containsKey("auto_recover")) autoRecoverCheck.isChecked = extras.getBoolean("auto_recover")
        extras.getString("tunnel_url")?.let(tunnelUrlEdit::setText)
        extras.getString("tunnel_id")?.let(tunnelIdEdit::setText)
        extras.getString("tunnel_token")?.let(tunnelTokenEdit::setText)
        extras.getString("tunnel_target")?.let(tunnelTargetEdit::setText)
    }

    private fun updateAccessStatus() {
        val connected = EntryAccessibilityService.instance != null
        val text = "无障碍服务: " + when {
            connected -> "已连接"
            EntryAccessibilityService.isEnabled(this) -> "已开启（等待系统连接）"
            else -> "未开启"
        }
        if (text != accessText) {
            accessText = text
            accessView.text = text
        }
    }

    private fun clearAutoField(edit: EditText, last: String?) {
        if (last != null && edit.text.toString().trim() == last) edit.setText("")
    }

    private fun syncField(edit: EditText, value: String?, last: String?): String? {
        if (value.isNullOrEmpty()) return last
        val cur = edit.text.toString().trim()
        if (cur.isEmpty() || cur == last) {
            if (cur != value) edit.setText(value)
            return value
        }
        return last
    }

    private fun appendLog(line: String) {
        val ts = timeFmt.format(Date())
        statusView.append("$ts $line\n")
        val text = statusView.text
        if (text.length > MAX_LOG_CHARS) statusView.text = text.subSequence(text.length - TRIM_LOG_CHARS, text.length)
    }

    private fun openWirelessDebugging() {
        val intent = Intent(TileService.ACTION_QS_TILE_PREFERENCES).putExtra(
            Intent.EXTRA_COMPONENT_NAME,
            ComponentName("com.android.settings", "com.android.settings.development.qstile.DevelopmentTiles\$WirelessDebugging"),
        )
        try {
            startActivity(intent)
            return
        } catch (_: Exception) {
        }
        try {
            startActivity(Intent(Settings.ACTION_APPLICATION_DEVELOPMENT_SETTINGS))
        } catch (e: Exception) {
            appendLog("无法打开无线调试设置: ${e.message}")
        }
    }

    private fun startFlow() {
        if (running) return
        val cfg = currentConfig()
        cfg.validationError()?.let {
            appendLog(it)
            return
        }
        if (cfg.autoRecover && Build.VERSION.SDK_INT >= 33 &&
            checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED
        ) {
            requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS), 100)
        }
        savePrefs()
        // 丢弃上一轮自动填充的配对信息，避免复用过期配对码/端口；手动填写内容保留。
        clearAutoField(pairCodeEdit, lastCode)
        clearAutoField(pairAddrEdit, lastPair)
        clearAutoField(connectAddrEdit, lastConnect)
        lastCode = null
        lastPair = null
        lastConnect = null
        PairingCapture.reset()
        val opts = FlowOptions(
            manualCode = pairCodeEdit.text.toString().trim(),
            manualPairAddr = pairAddrEdit.text.toString().trim(),
            manualConnectAddr = connectAddrEdit.text.toString().trim(),
        )
        running = true
        startButton.isEnabled = false
        window.addFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
        appendLog("开始配对并部署")
        if (opts.manualCode.isEmpty() || opts.manualPairAddr.isEmpty()) {
            appendLog("请在新打开的无线调试页面点“使用配对码配对设备”")
            handler.postDelayed({ openWirelessDebugging() }, 600)
        }
        Thread {
            val result = DeployFlow(applicationContext) { line ->
                runOnUiThread { if (!isFinishing) appendLog(line) }
            }.run(cfg.toAgentConfig(), opts)
            runOnUiThread {
                if (isFinishing) return@runOnUiThread
                running = false
                startButton.isEnabled = true
                window.clearFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
                when (result) {
                    is FlowResult.Success -> {
                        appendLog("== 部署成功 == dir=${result.dir} pids=${result.pids}")
                        if (autoRecoverCheck.isChecked) appendLog("已保留无障碍服务用于开机自动恢复")
                    }
                    is FlowResult.Failure -> appendLog("== 部署失败 == ${result.message}")
                }
                val bring = Intent(this, MainActivity::class.java)
                    .addFlags(Intent.FLAG_ACTIVITY_REORDER_TO_FRONT or Intent.FLAG_ACTIVITY_SINGLE_TOP)
                runCatching { startActivity(bring) }
            }
        }.start()
    }

    private companion object {
        const val POLL_MS = 300L
        const val MAX_LOG_CHARS = 20_000
        const val TRIM_LOG_CHARS = 16_000
    }
}
