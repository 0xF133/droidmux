package com.droidmux.entry

import java.security.MessageDigest

data class ShellResult(val exitCode: Int, val stdout: String = "", val stderr: String = "")

/** ADB shell channel obtained after wireless-debugging pairing succeeds. */
interface Shell {
    fun exec(command: String, stdin: ByteArray? = null): ShellResult
}

/** Closes the entry app's accessibility permission after a successful deploy. */
interface AccessibilityControl {
    fun disable()
}

data class Artifact(
    val remoteName: String,
    val bytes: ByteArray,
    val args: List<String> = emptyList(),
    val mode: String = "755",
)

data class DeployConfig(
    val candidateDirs: List<String> = listOf(
        "/data/local/tmp/.droidmux",
        "\${TMPDIR:-/data/local/tmp}/.droidmux",
        "\$HOME/.local/.droidmux",
    ),
    val dirMode: String = "700",
    val startWaitAttempts: Int = 20,
    val startWaitMs: Long = 100,
    val sleeper: (Long) -> Unit = { Thread.sleep(it) },
)

enum class Stage { VALIDATE, PATH, WRITE, VERIFY, PERMISSION, START, ACCESSIBILITY }

sealed interface DeployResult {
    data class Success(val dir: String, val pids: Map<String, Long>) : DeployResult
    data class Failure(
        val stage: Stage,
        val message: String,
        val rolledBack: Boolean,
        val rollbackError: String? = null,
    ) : DeployResult
}

/**
 * Deploys daemon/tunnel binaries over an already-established ADB shell channel
 * (UID 2000, no root).
 *
 * Command sequence:
 * 1. Path selection: `/data/local/tmp/.droidmux`, then `${TMPDIR:-/data/local/tmp}/.droidmux`,
 *    then `$HOME/.local/.droidmux`;
 *    mkdir -p, writable/executable tests, chmod dirMode.
 * 2. Write each artifact to `.<name>.tmp` via stdin, chmod 700, atomic mv;
 *    verify with `sha256sum`; set final mode.
 * 3. Start each artifact with `nohup <path> <args> >/dev/null 2>&1 & echo $!`,
 *    then poll `kill -0 <pid>`. `{dir}` in args is replaced with the resolved directory.
 * 4. Call [AccessibilityControl.disable]. Any failure rolls back: kill started
 *    pids, remove tmp/deployed files, rmdir the empty directory.
 *
 * Wireless-debugging pairing constraints (caller responsibility before deploy):
 * - Keep the screen unlocked and the entry app in the foreground; the system
 *   pairing dialog/code is short-lived.
 * - Pairing port and debug connect port are different ephemeral ports; both
 *   must be rediscovered on every run.
 * - Order: enable wireless debugging -> open pairing dialog -> read pairing
 *   port + code -> complete pairing before the dialog closes -> wait for
 *   confirmation -> connect shell -> verify uid=2000 -> call this deployer.
 * - Never reuse the pairing port for the shell connection; retry connect with
 *   short backoff, and restart the whole flow if the pairing dialog closed.
 *
 * See docs/entry-deployer.md for full command and timing details.
 */
class Deployer(
    private val shell: Shell,
    private val accessibility: AccessibilityControl? = null,
    private val config: DeployConfig = DeployConfig(),
) {
    fun deploy(artifacts: List<Artifact>): DeployResult {
        validate(artifacts)?.let { return it }

        val state = RollbackState()

        var dir: String? = null
        for (raw in config.candidateDirs) {
            val cmd = "d=$raw; mkdir -p \"\$d\" && test -d \"\$d\" && test -w \"\$d\" && test -x \"\$d\" && printf '%s' \"\$d\""
            val r = shell.exec(cmd)
            val out = r.stdout.trim()
            if (r.exitCode == 0 && out.startsWith("/")) {
                dir = out
                break
            }
        }
        if (dir == null) return fail(Stage.PATH, "no writable candidate directory", state)
        state.dir = dir
        if (shell.exec("chmod ${config.dirMode} ${quote(dir)}").exitCode != 0) {
            return fail(Stage.PATH, "failed to chmod directory", state)
        }

        for (a in artifacts) {
            val tmp = "$dir/.${a.remoteName}.tmp"
            val dest = "$dir/${a.remoteName}"
            state.tmps += tmp

            val writeCmd = "cat > ${quote(tmp)} && chmod 700 ${quote(tmp)} && mv -f ${quote(tmp)} ${quote(dest)}"
            val wr = shell.exec(writeCmd, a.bytes)
            if (wr.exitCode != 0) {
                return fail(Stage.WRITE, "write ${a.remoteName} failed: ${detail(wr)}", state)
            }
            state.deployed += dest

            val vr = shell.exec("sha256sum ${quote(dest)}")
            val actual = vr.stdout.trim().split(Regex("\\s+")).firstOrNull()?.lowercase() ?: ""
            if (vr.exitCode != 0 || actual != sha256Hex(a.bytes)) {
                return fail(Stage.VERIFY, "verify ${a.remoteName} failed: ${detail(vr)}", state)
            }

            val pr = shell.exec("chmod ${a.mode} ${quote(dest)}")
            if (pr.exitCode != 0) {
                return fail(Stage.PERMISSION, "chmod ${a.remoteName} failed: ${detail(pr)}", state)
            }
        }

        for (a in artifacts) {
            val dest = "$dir/${a.remoteName}"
            val argv = (listOf(dest) + a.args.map { it.replace("{dir}", dir) }).joinToString(" ") { quote(it) }
            val sr = shell.exec("nohup $argv >/dev/null 2>&1 & echo \$!")
            val pid = sr.stdout.trim().toLongOrNull()
            if (sr.exitCode != 0 || pid == null || pid <= 0) {
                return fail(Stage.START, "start ${a.remoteName} failed: ${detail(sr)}", state)
            }
            state.pids[a.remoteName] = pid

            var alive = false
            repeat(config.startWaitAttempts.coerceAtLeast(1)) {
                if (!alive) {
                    config.sleeper(config.startWaitMs)
                    if (shell.exec("kill -0 $pid").exitCode == 0) alive = true
                }
            }
            if (!alive) {
                return fail(Stage.START, "process ${a.remoteName} (pid $pid) exited", state)
            }
        }

        try {
            accessibility?.disable()
        } catch (e: Exception) {
            return fail(Stage.ACCESSIBILITY, "disable accessibility failed: ${e.message ?: "error"}", state)
        }

        return DeployResult.Success(dir, state.pids.toMap())
    }

    private fun validate(artifacts: List<Artifact>): DeployResult.Failure? {
        if (artifacts.isEmpty()) return invalid("no artifacts")
        if (!MODE_RE.matches(config.dirMode)) return invalid("invalid dirMode ${config.dirMode}")
        val names = mutableSetOf<String>()
        for (a in artifacts) {
            if (!NAME_RE.matches(a.remoteName) || a.remoteName == "." || a.remoteName == "..") {
                return invalid("invalid artifact name ${a.remoteName}")
            }
            if (!names.add(a.remoteName)) return invalid("duplicate artifact name ${a.remoteName}")
            if (a.bytes.isEmpty()) return invalid("empty artifact ${a.remoteName}")
            if (!MODE_RE.matches(a.mode)) return invalid("invalid mode ${a.mode}")
        }
        return null
    }

    private data class RollbackState(
        var dir: String? = null,
        val tmps: MutableList<String> = mutableListOf(),
        val deployed: MutableList<String> = mutableListOf(),
        val pids: LinkedHashMap<String, Long> = linkedMapOf(),
    )

    private fun fail(stage: Stage, message: String, state: RollbackState): DeployResult.Failure {
        val cmds = mutableListOf<String>()
        if (state.pids.isNotEmpty()) {
            cmds += "kill ${state.pids.values.joinToString(" ")} 2>/dev/null || true"
        }
        val files = (state.tmps + state.deployed).distinct()
        if (files.isNotEmpty()) {
            cmds += "rm -f ${files.joinToString(" ") { quote(it) }}"
        }
        state.dir?.let { cmds += "rmdir ${quote(it)} 2>/dev/null || true" }

        var rollbackError: String? = null
        for (cmd in cmds) {
            val r = shell.exec(cmd)
            if (r.exitCode != 0 && rollbackError == null) {
                rollbackError = "exit=${r.exitCode} ${r.stderr.trim()}".trim()
            }
        }
        return DeployResult.Failure(stage, message, rolledBack = rollbackError == null, rollbackError = rollbackError)
    }

    private fun invalid(message: String) =
        DeployResult.Failure(Stage.VALIDATE, message, rolledBack = true)

    private fun detail(r: ShellResult): String {
        val extra = listOf(r.stderr.trim(), r.stdout.trim()).filter { it.isNotEmpty() }.joinToString(" ")
        return if (extra.isEmpty()) "exit=${r.exitCode}" else "exit=${r.exitCode}: $extra"
    }

    private fun quote(s: String): String = "'" + s.replace("'", "'\\''") + "'"

    private fun sha256Hex(bytes: ByteArray): String =
        MessageDigest.getInstance("SHA-256").digest(bytes)
            .joinToString("") { (it.toInt() and 0xff).toString(16).padStart(2, '0') }

    private companion object {
        val NAME_RE = Regex("[A-Za-z0-9._-]+")
        val MODE_RE = Regex("[0-7]{3,4}")
    }
}
