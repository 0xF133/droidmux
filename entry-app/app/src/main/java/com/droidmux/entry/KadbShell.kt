package com.droidmux.entry

import com.flyfishxu.kadb.Kadb

/** Adapts a paired Kadb ADB connection to the Deployer Shell interface. */
class KadbShell(private val kadb: Kadb) : Shell {
    override fun exec(command: String, stdin: ByteArray?): ShellResult {
        if (stdin == null) {
            val r = kadb.shell(command)
            return ShellResult(r.exitCode, r.output, r.errorOutput)
        }
        kadb.openShell(command).use { s ->
            s.write(stdin)
            s.closeStdin()
            val r = s.readAll()
            return ShellResult(r.exitCode, r.output, r.errorOutput)
        }
    }
}
