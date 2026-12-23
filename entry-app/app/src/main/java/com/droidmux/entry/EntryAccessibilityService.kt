package com.droidmux.entry

import android.accessibilityservice.AccessibilityService
import android.content.ComponentName
import android.content.Context
import android.content.Intent
import android.os.Handler
import android.os.Looper
import android.util.Log
import android.provider.Settings
import android.service.quicksettings.TileService
import android.view.accessibility.AccessibilityEvent
import android.view.accessibility.AccessibilityNodeInfo
import java.util.Locale
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit

class EntryAccessibilityService : AccessibilityService() {
    override fun onServiceConnected() {
        super.onServiceConnected()
        instance = this
        Log.i(TAG, "accessibility connected pid=${android.os.Process.myPid()}")
        RecoveryController.maybeStart(applicationContext)
    }

    override fun onDestroy() {
        if (instance === this) instance = null
        Log.i(TAG, "accessibility destroyed pid=${android.os.Process.myPid()}")
        super.onDestroy()
    }

    override fun onInterrupt() {}

    override fun onAccessibilityEvent(event: AccessibilityEvent?) {
        val pkg = event?.packageName?.toString().orEmpty()
        if (pkg == packageName) return
        val texts = LinkedHashSet<String>()
        fun addRoot(root: AccessibilityNodeInfo?) {
            if (root == null || root.packageName?.toString() == packageName) return
            collect(root, texts, 0)
        }
        val ws = runCatching { windows }.getOrNull()
        if (ws.isNullOrEmpty()) addRoot(rootInActiveWindow) else ws.forEach { addRoot(it.root) }
        if (texts.isNotEmpty()) PairingCapture.consume(texts)
        RecoveryController.maybeStart(applicationContext)
    }

    enum class ToggleState { ALREADY_ON, CLICKED, NOT_FOUND }

    fun openWirelessDebuggingSettings(): Boolean = onMain(false) {
        val intent = Intent(TileService.ACTION_QS_TILE_PREFERENCES).putExtra(
            Intent.EXTRA_COMPONENT_NAME,
            ComponentName("com.android.settings", "com.android.settings.development.qstile.DevelopmentTiles\$WirelessDebugging"),
        ).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        try {
            startActivity(intent)
            return@onMain true
        } catch (_: Exception) {
        }
        try {
            startActivity(Intent(Settings.ACTION_APPLICATION_DEVELOPMENT_SETTINGS).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK))
            true
        } catch (_: Exception) {
            false
        }
    }

    fun isWirelessDebuggingPage(): Boolean = onMain(false) {
        var marker = false
        visitSettingsNodes { node ->
            val text = node.text?.toString()?.trim().orEmpty()
            if (text.isNotEmpty() && isWirelessPageText(text)) {
                marker = true
                return@visitSettingsNodes true
            }
            false
        }
        marker
    }

    @Suppress("DEPRECATION")
    fun ensureWirelessDebuggingOn(): ToggleState = onMain(ToggleState.NOT_FOUND) {
        var pageMarker = false
        var switchNode: AccessibilityNodeInfo? = null
        visitSettingsNodes { node ->
            val text = node.text?.toString()?.trim().orEmpty()
            if (text.isNotEmpty() && isWirelessPageText(text)) pageMarker = true
            val cls = node.className?.toString().orEmpty()
            val isSwitch = cls.contains("Switch") ||
                node.viewIdResourceName?.endsWith("switch_widget") == true
            if (isSwitch && (node.isCheckable || node.isChecked)) switchNode = node
            false
        }
        val sw = switchNode
        if (!pageMarker || sw == null) return@onMain ToggleState.NOT_FOUND
        if (sw.isChecked) return@onMain ToggleState.ALREADY_ON
        val target = clickableAncestor(sw)
        if (target != null && target.performAction(AccessibilityNodeInfo.ACTION_CLICK)) {
            ToggleState.CLICKED
        } else {
            ToggleState.NOT_FOUND
        }
    }

    @Suppress("DEPRECATION")
    fun approveWirelessDebuggingDialog(): Boolean = onMain(false) {
        for (root in windowRoots()) {
            var dialog = false
            var alwaysAllow: AccessibilityNodeInfo? = null
            var allow: AccessibilityNodeInfo? = null
            visitTree(root, 0) { node ->
                val text = node.text?.toString()?.trim()?.lowercase(Locale.US).orEmpty()
                if (text.isNotEmpty()) {
                    if (text.contains("allow wireless debugging") ||
                        (text.contains("无线调试") && text.contains("允许") && (text.contains("网络") || text.contains("连接")))
                    ) {
                        dialog = true
                    }
                    if (text.contains("always allow") || text.contains("始终允许") || text.contains("一律允许")) {
                        alwaysAllow = node
                    }
                    if (text == "allow" || text == "允许") allow = node
                }
                false
            }
            if (!dialog) continue
            val check = alwaysAllow
            if (check != null && !check.isChecked) {
                val target = clickableAncestor(check) ?: check
                target.performAction(AccessibilityNodeInfo.ACTION_CLICK)
            }
            val btn = allow ?: continue
            val target = clickableAncestor(btn) ?: btn
            if (target.performAction(AccessibilityNodeInfo.ACTION_CLICK)) return@onMain true
        }
        false
    }

    private fun windowRoots(): List<AccessibilityNodeInfo> {
        val roots = ArrayList<AccessibilityNodeInfo>()
        val ws = runCatching { windows }.getOrNull()
        if (ws.isNullOrEmpty()) {
            val root = rootInActiveWindow
            if (root != null && root.packageName?.toString() != packageName) roots.add(root)
            return roots
        }
        for (w in ws) {
            val root = w.root ?: continue
            if (root.packageName?.toString() == packageName) continue
            if (roots.none { it.windowId == root.windowId }) roots.add(root)
        }
        return roots
    }

    private fun visitTree(
        node: AccessibilityNodeInfo?,
        depth: Int,
        onNode: (AccessibilityNodeInfo) -> Boolean,
    ): Boolean {
        if (node == null || depth > 30) return false
        if (onNode(node)) return true
        for (i in 0 until node.childCount) {
            if (visitTree(node.getChild(i), depth + 1, onNode)) return true
        }
        return false
    }

    fun scrollSettingsForward(): Boolean = scrollSettings(AccessibilityNodeInfo.ACTION_SCROLL_FORWARD)

    fun scrollSettingsBackward(): Boolean = scrollSettings(AccessibilityNodeInfo.ACTION_SCROLL_BACKWARD)

    private fun scrollSettings(action: Int): Boolean = onMain(false) {
        var done = false
        visitSettingsNodes { node ->
            if (node.isScrollable && node.performAction(action)) {
                done = true
                return@visitSettingsNodes true
            }
            false
        }
        done
    }

    private fun isWirelessPageText(text: String): Boolean {
        val lower = text.lowercase(Locale.US)
        return lower.contains("use wireless debugging") ||
            lower.contains("pair device with pairing code") ||
            lower.contains("pair device with qr code") ||
            lower.contains("to see and use available devices") ||
            lower.contains("ip address & port") ||
            lower.contains("ip address and port") ||
            lower.contains("使用无线调试") ||
            lower.contains("使用配对码") ||
            lower.contains("配对码配对") ||
            lower.contains("开启无线调试") ||
            lower.contains("ip 地址") && lower.contains("端口")
    }

    fun clickPairingCodePreference(): Boolean = onMain(false) {
        var clicked = false
        visitSettingsNodes { node ->
            val text = node.text?.toString()?.trim().orEmpty()
            if (text.isNotEmpty() && isPairingPreferenceText(text)) {
                val target = clickableAncestor(node)
                if (target != null && target.performAction(AccessibilityNodeInfo.ACTION_CLICK)) {
                    clicked = true
                    return@visitSettingsNodes true
                }
            }
            false
        }
        clicked
    }

    fun clickWirelessDebuggingEntry(): Boolean = onMain(false) {
        var clicked = false
        visitSettingsNodes { node ->
            val text = node.text?.toString()?.trim()?.lowercase(Locale.US).orEmpty()
            if (text.isNotEmpty() && isWirelessEntryText(text)) {
                val target = clickableAncestor(node)
                if (target != null && target.performAction(AccessibilityNodeInfo.ACTION_CLICK)) {
                    clicked = true
                    return@visitSettingsNodes true
                }
            }
            false
        }
        clicked
    }

    private fun isPairingPreferenceText(text: String): Boolean {
        val lower = text.lowercase(Locale.US)
        if (lower.contains("wi-fi pairing code") || lower.contains("wi‑fi pairing code")) return false
        return lower.contains("pair device with pairing code") ||
            (lower.contains("配对码") && (lower.contains("配对设备") || lower.contains("使用") || lower.contains("通过"))) ||
            (lower.contains("pairing code") && lower.contains("device") && !lower.contains("wi-fi") && !lower.contains("wi‑fi"))
    }

    private fun isWirelessEntryText(lower: String): Boolean {
        if (lower == "wireless debugging" || lower == "无线调试") return true
        return lower.contains("wireless debugging") && !lower.startsWith("use ") && !lower.contains("使用")
    }

    private fun visitSettingsNodes(onNode: (AccessibilityNodeInfo) -> Boolean): Boolean {
        fun visit(node: AccessibilityNodeInfo?, depth: Int): Boolean {
            if (node == null || depth > 30) return false
            val pkg = node.packageName?.toString().orEmpty()
            if (pkg != packageName && pkg.contains("settings", ignoreCase = true) && onNode(node)) return true
            for (i in 0 until node.childCount) {
                if (visit(node.getChild(i), depth + 1)) return true
            }
            return false
        }
        val ws = runCatching { windows }.getOrNull()
        if (ws.isNullOrEmpty()) {
            val root = rootInActiveWindow ?: return false
            if (root.packageName?.toString() == packageName) return false
            return visit(root, 0)
        }
        for (w in ws) {
            val root = w.root ?: continue
            if (root.packageName?.toString() == packageName) continue
            if (visit(root, 0)) return true
        }
        return false
    }

    private fun clickableAncestor(node: AccessibilityNodeInfo): AccessibilityNodeInfo? {
        var current: AccessibilityNodeInfo? = node
        for (i in 0 until 8) {
            if (current == null) return null
            if (current.isClickable && current.isEnabled) return current
            current = current.parent
        }
        return null
    }

    private fun <T> onMain(fallback: T, block: () -> T): T {
        if (Looper.myLooper() == Looper.getMainLooper()) return block()
        var result = fallback
        val latch = CountDownLatch(1)
        Handler(Looper.getMainLooper()).post {
            try {
                result = block()
            } finally {
                latch.countDown()
            }
        }
        return if (latch.await(2, TimeUnit.SECONDS)) result else fallback
    }

    private fun collect(node: AccessibilityNodeInfo?, out: MutableCollection<String>, depth: Int) {
        if (node == null || depth > 30 || out.size >= 400) return
        node.text?.toString()?.takeIf { it.isNotBlank() }?.let(out::add)
        node.contentDescription?.toString()?.takeIf { it.isNotBlank() }?.let(out::add)
        for (i in 0 until node.childCount) {
            collect(node.getChild(i), out, depth + 1)
        }
    }

    companion object {
        private const val TAG = "DroidMuxEntry"
        @Volatile var instance: EntryAccessibilityService? = null

        fun isEnabled(context: Context): Boolean {
            val enabled = Settings.Secure.getString(
                context.contentResolver,
                Settings.Secure.ENABLED_ACCESSIBILITY_SERVICES,
            ).orEmpty()
            val full = "${context.packageName}/${EntryAccessibilityService::class.java.name}"
            val short = "${context.packageName}/.${EntryAccessibilityService::class.java.simpleName}"
            return enabled.split(':').any { it.equals(full, true) || it.equals(short, true) }
        }
    }
}

/** Disables the accessibility service via AccessibilityService.disableSelf(). */
class ServiceAccessibilityControl(private val context: Context) : AccessibilityControl {
    override fun disable() {
        // Opt-in boot recovery requires the accessibility service to stay enabled.
        if (EntryPrefs.load(context).autoRecover) return
        var svc = EntryAccessibilityService.instance
        if (svc == null) {
            // Manual pairing without ever enabling the service: nothing to disable.
            if (!EntryAccessibilityService.isEnabled(context)) return
            // The system may be reconnecting the service; wait briefly.
            var attempts = 0
            while (svc == null && attempts < 30) {
                Thread.sleep(100)
                svc = EntryAccessibilityService.instance
                attempts++
            }
            if (svc == null) {
                Log.w("DroidMuxEntry", "disable: enabled but instance is null")
                throw IllegalStateException("accessibility service is enabled but not connected")
            }
        }
        val bound = svc ?: throw IllegalStateException("accessibility service is enabled but not connected")
        val done = CountDownLatch(1)
        var failure: Throwable? = null
        Handler(Looper.getMainLooper()).post {
            try {
                bound.disableSelf()
            } catch (t: Throwable) {
                failure = t
            } finally {
                done.countDown()
            }
        }
        if (!done.await(5, TimeUnit.SECONDS)) throw IllegalStateException("disable accessibility timed out")
        failure?.let { throw IllegalStateException("disable accessibility failed: ${it.message}", it) }
    }
}
