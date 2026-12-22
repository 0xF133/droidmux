package com.droidmux.entry

import android.app.Application
import com.flyfishxu.kadb.cert.KadbCert
import com.flyfishxu.kadb.cert.OkioFilePrivateKeyStore
import okio.FileSystem
import okio.Path.Companion.toPath
import java.io.File

class EntryApp : Application() {
    override fun onCreate() {
        super.onCreate()
        KadbCert.configure(
            store = OkioFilePrivateKeyStore(
                File(filesDir, "adb_key.pem").absolutePath.toPath(),
                FileSystem.SYSTEM,
            ),
        )
    }
}
