package com.droidmux.entry

import android.content.Context

data class EntryConfig(
    val url: String = "",
    val deviceId: String = "",
    val psk: String = "",
    val token: String = "",
    val replayWindow: String = "",
    val strict: Boolean = false,
    val tunnelUrl: String = "",
    val tunnelId: String = "",
    val tunnelToken: String = "",
    val tunnelTarget: String = DEFAULT_TUNNEL_TARGET,
    val autoRecover: Boolean = false,
) {
    fun toAgentConfig() = AgentConfig(
        url = url.trim(),
        deviceId = deviceId.trim(),
        psk = psk.trim(),
        token = token.trim(),
        replayWindow = replayWindow.trim(),
        strict = strict,
        tunnelUrl = tunnelUrl.trim(),
        tunnelId = tunnelId.trim(),
        tunnelToken = tunnelToken.trim(),
        tunnelTarget = tunnelTarget.trim().ifEmpty { DEFAULT_TUNNEL_TARGET },
    )

    fun validationError(): String? {
        val u = url.trim()
        val id = deviceId.trim()
        val pskValue = psk.trim()
        val tokenValue = token.trim()
        val tun = tunnelUrl.trim()
        val rw = replayWindow.trim()
        if (rw.isNotEmpty() && !Regex("^[0-9]+(ns|us|µs|ms|s|m|h)$").matches(rw)) {
            return "Replay window 格式如 5m / 1h"
        }
        if (!u.startsWith("ws://") && !u.startsWith("wss://")) return "请填写 ws:// 或 wss:// C2 地址"
        if (id.isEmpty()) return "请填写 device-id"
        if (tun.isNotEmpty() && !tun.startsWith("ws://") && !tun.startsWith("wss://")) {
            return "隧道地址需为 ws:// 或 wss://"
        }
        if (strict) {
            if (!u.startsWith("wss://")) return "严格模式要求 wss:// C2 地址"
            if (pskValue.isEmpty() || tokenValue.isEmpty()) return "严格模式要求填写 PSK 与 Device Token"
            if (tun.isNotEmpty() && (!tun.startsWith("wss://") || tunnelToken.trim().isEmpty())) {
                return "严格模式要求隧道 wss:// 地址与 token"
            }
        }
        return null
    }

    companion object {
        const val DEFAULT_TUNNEL_TARGET = "127.0.0.1:5555"
    }
}

object EntryPrefs {
    private const val PREFS = "entry"
    private const val KEY_URL = "url"
    private const val KEY_DEVICE_ID = "device_id"
    private const val KEY_PSK = "psk"
    private const val KEY_TOKEN = "token"
    private const val KEY_REPLAY_WINDOW = "replay_window"
    private const val KEY_STRICT = "strict"
    private const val KEY_TUNNEL_URL = "tunnel_url"
    private const val KEY_TUNNEL_ID = "tunnel_id"
    private const val KEY_TUNNEL_TOKEN = "tunnel_token"
    private const val KEY_TUNNEL_TARGET = "tunnel_target"
    private const val KEY_AUTO_RECOVER = "auto_recover"
    private const val KEY_PENDING_RECOVERY = "pending_recovery"
    private const val KEY_LAST_RECOVERY = "last_recovery"

    fun load(context: Context): EntryConfig {
        val p = context.getSharedPreferences(PREFS, Context.MODE_PRIVATE)
        return EntryConfig(
            url = p.getString(KEY_URL, "").orEmpty(),
            deviceId = p.getString(KEY_DEVICE_ID, "").orEmpty(),
            psk = p.getString(KEY_PSK, "").orEmpty(),
            token = p.getString(KEY_TOKEN, "").orEmpty(),
            replayWindow = p.getString(KEY_REPLAY_WINDOW, "").orEmpty(),
            strict = p.getBoolean(KEY_STRICT, false),
            tunnelUrl = p.getString(KEY_TUNNEL_URL, "").orEmpty(),
            tunnelId = p.getString(KEY_TUNNEL_ID, "").orEmpty(),
            tunnelToken = p.getString(KEY_TUNNEL_TOKEN, "").orEmpty(),
            tunnelTarget = p.getString(KEY_TUNNEL_TARGET, EntryConfig.DEFAULT_TUNNEL_TARGET)
                .orEmpty().ifEmpty { EntryConfig.DEFAULT_TUNNEL_TARGET },
            autoRecover = p.getBoolean(KEY_AUTO_RECOVER, false),
        )
    }

    fun save(context: Context, cfg: EntryConfig) {
        context.getSharedPreferences(PREFS, Context.MODE_PRIVATE).edit()
            .putString(KEY_URL, cfg.url.trim())
            .putString(KEY_DEVICE_ID, cfg.deviceId.trim())
            .putString(KEY_PSK, cfg.psk.trim())
            .putString(KEY_TOKEN, cfg.token.trim())
            .putString(KEY_REPLAY_WINDOW, cfg.replayWindow.trim())
            .putBoolean(KEY_STRICT, cfg.strict)
            .putString(KEY_TUNNEL_URL, cfg.tunnelUrl.trim())
            .putString(KEY_TUNNEL_ID, cfg.tunnelId.trim())
            .putString(KEY_TUNNEL_TOKEN, cfg.tunnelToken.trim())
            .putString(KEY_TUNNEL_TARGET, cfg.tunnelTarget.trim().ifEmpty { EntryConfig.DEFAULT_TUNNEL_TARGET })
            .putBoolean(KEY_AUTO_RECOVER, cfg.autoRecover)
            .apply()
    }

    fun pendingRecovery(context: Context): Boolean =
        context.getSharedPreferences(PREFS, Context.MODE_PRIVATE).getBoolean(KEY_PENDING_RECOVERY, false)

    fun setPendingRecovery(context: Context, pending: Boolean) {
        context.getSharedPreferences(PREFS, Context.MODE_PRIVATE).edit()
            .putBoolean(KEY_PENDING_RECOVERY, pending).apply()
    }

    fun lastRecovery(context: Context): String? =
        context.getSharedPreferences(PREFS, Context.MODE_PRIVATE).getString(KEY_LAST_RECOVERY, null)

    fun setLastRecovery(context: Context, text: String) {
        context.getSharedPreferences(PREFS, Context.MODE_PRIVATE).edit()
            .putString(KEY_LAST_RECOVERY, text).apply()
    }
}
