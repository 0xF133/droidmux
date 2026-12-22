package com.droidmux.entry

import android.Manifest
import android.app.KeyguardManager
import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.os.Build
import android.os.PowerManager
import android.os.SystemClock
import android.util.Log
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale
import java.util.concurrent.atomic.AtomicBoolean

/** Best-effort no-root recovery after reboot: drive Wireless debugging UI, then reuse pairing. */
object RecoveryController {
    private const val TAG = "DroidMuxRecovery"
    private const val CHECK_INTERVAL_MS = 500L
    private const val PAGE_WAIT_MS = 20_000L
    private const val PAIRING_CLICK_WAIT_MS = 5_000L
    private val running = AtomicBoolean(false)
    @Volatile private var lastCheck = 0L

    fun maybeStart(context: Context) {
        val now = SystemClock.elapsedRealtime()
        if (now - lastCheck < CHECK_INTERVAL_MS) return
        lastCheck = now
        val app = context.applicationContext
        if (running.get()) return
        val cfg = EntryPrefs.load(app)
        if (!cfg.autoRecover || !EntryPrefs.pendingRecovery(app)) return
        val svc = EntryAccessibilityService.instance ?: return
        val km = app.getSystemService(KeyguardManager::class.java)
        val pm = app.getSystemService(PowerManager::class.java)
        if (km?.isKeyguardLocked == true || pm?.isInteractive != true) return
        if (!running.compareAndSet(false, true)) return
        Thread({ runRecovery(app, svc, cfg) }, "droidmux-recovery").start()
    }

    private fun runRecovery(app: Context, svc: EntryAccessibilityService, cfg: EntryConfig) {
        var resultText = "未执行"
        try {
            val invalid = cfg.validationError()
            if (invalid != null) {
                resultText = "配置无效: $invalid"
                Log.w(TAG, resultText)
            } else {
                var success = false
                for (attempt in 1..2) {
                    val result = attemptRecovery(app, svc, cfg)
                    if (result is FlowResult.Success) {
                        success = true
                        resultText = "恢复成功: ${result.dir} pids=${result.pids}"
                        break
                    }
                    resultText = "恢复失败: ${(result as FlowResult.Failure).message}"
                    Log.w(TAG, "attempt $attempt: $resultText")
                    if (attempt < 2) Thread.sleep(2_000)
                }
                if (!success) RecoveryNotifier.notifyFailure(app, resultText)
            }
        } catch (e: Exception) {
            resultText = "恢复异常: ${e.message ?: e.javaClass.simpleName}"
            Log.w(TAG, resultText)
            RecoveryNotifier.notifyFailure(app, resultText)
        } finally {
            val ts = SimpleDateFormat("MM-dd HH:mm:ss", Locale.US).format(Date())
            EntryPrefs.setLastRecovery(app, "$ts $resultText")
            EntryPrefs.setPendingRecovery(app, false)
            running.set(false)
        }
    }

    private fun waitForWirelessPage(svc: EntryAccessibilityService): Boolean {
        val deadline = System.currentTimeMillis() + PAGE_WAIT_MS
        var scrolls = 0
        while (System.currentTimeMillis() < deadline) {
            if (svc.isWirelessDebuggingPage()) return true
            if (svc.clickWirelessDebuggingEntry()) {
                Thread.sleep(700)
                continue
            }
            if (scrolls < 12) {
                svc.scrollSettingsForward()
            } else if (scrolls < 24) {
                svc.scrollSettingsBackward()
            } else {
                break
            }
            scrolls++
            Thread.sleep(350)
        }
        return svc.isWirelessDebuggingPage()
    }

    private fun enableWirelessDebugging(svc: EntryAccessibilityService): Boolean {
        val deadline = System.currentTimeMillis() + 12_000L
        while (System.currentTimeMillis() < deadline) {
            if (!svc.isWirelessDebuggingPage()) {
                Thread.sleep(300)
                continue
            }
            when (svc.ensureWirelessDebuggingOn()) {
                EntryAccessibilityService.ToggleState.ALREADY_ON -> return true
                EntryAccessibilityService.ToggleState.CLICKED -> {
                    val dialogEnd = System.currentTimeMillis() + 3_000L
                    while (System.currentTimeMillis() < dialogEnd) {
                        if (svc.approveWirelessDebuggingDialog()) break
                        Thread.sleep(250)
                    }
                    Thread.sleep(500)
                    val confirmEnd = System.currentTimeMillis() + 6_000L
                    while (System.currentTimeMillis() < confirmEnd) {
                        if (svc.ensureWirelessDebuggingOn() == EntryAccessibilityService.ToggleState.ALREADY_ON) return true
                        if (svc.approveWirelessDebuggingDialog()) Thread.sleep(400)
                        else Thread.sleep(300)
                    }
                    return false
                }
                EntryAccessibilityService.ToggleState.NOT_FOUND -> Thread.sleep(300)
            }
        }
        return false
    }

    private fun attemptRecovery(app: Context, svc: EntryAccessibilityService, cfg: EntryConfig): FlowResult {
        svc.openWirelessDebuggingSettings()
        if (!waitForWirelessPage(svc)) return FlowResult.Failure("未能打开无线调试设置页")
        if (!enableWirelessDebugging(svc)) return FlowResult.Failure("未能开启无线调试")
        return DeployFlow(app) { line -> Log.i(TAG, line) }.run(
            cfg.toAgentConfig(),
            FlowOptions(
                reusePairedHost = true,
                onPairingNeeded = {
                    val end = System.currentTimeMillis() + PAIRING_CLICK_WAIT_MS
                    while (System.currentTimeMillis() < end) {
                        if (svc.clickPairingCodePreference()) break
                        Thread.sleep(300)
                    }
                },
            ),
        )
    }
}

private object RecoveryNotifier {
    private const val CHANNEL_ID = "droidmux_recovery"
    private const val NOTIFY_ID = 1001

    @Suppress("UNUSED_PARAMETER")
    fun notifyFailure(context: Context, text: String) {
        if (Build.VERSION.SDK_INT >= 33 &&
            context.checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED
        ) {
            return
        }
        val nm = context.getSystemService(NotificationManager::class.java) ?: return
        nm.createNotificationChannel(
            NotificationChannel(CHANNEL_ID, "DroidMux 自动恢复", NotificationManager.IMPORTANCE_DEFAULT),
        )
        val intent = Intent(context, MainActivity::class.java).addFlags(
            Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_CLEAR_TOP or Intent.FLAG_ACTIVITY_SINGLE_TOP,
        ).putExtra("auto", true)
        val pi = PendingIntent.getActivity(
            context, NOTIFY_ID, intent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
        val n = Notification.Builder(context, CHANNEL_ID)
            .setSmallIcon(android.R.drawable.stat_notify_sync)
            .setContentTitle("DroidMux 自动恢复")
            .setContentText(text.take(120))
            .setContentIntent(pi)
            .setAutoCancel(true)
            .build()
        try {
            nm.notify(NOTIFY_ID, n)
        } catch (_: SecurityException) {
        }
    }
}
