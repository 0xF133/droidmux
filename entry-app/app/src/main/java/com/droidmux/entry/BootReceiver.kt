package com.droidmux.entry

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent

class BootReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        if (intent.action != Intent.ACTION_BOOT_COMPLETED) return
        val app = context.applicationContext
        if (!EntryPrefs.load(app).autoRecover) return
        EntryPrefs.setPendingRecovery(app, true)
        RecoveryController.maybeStart(app)
    }
}
