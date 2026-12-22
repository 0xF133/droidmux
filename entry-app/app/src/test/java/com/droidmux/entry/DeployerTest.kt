package com.droidmux.entry

import java.security.MessageDigest

private fun check(cond: Boolean, msg: String) {
    if (!cond) throw AssertionError(msg)
}

internal class FakeShell(private val handler: (String, ByteArray?) -> ShellResult) : Shell {
    val commands = mutableListOf<String>()
    val stdins = mutableListOf<ByteArray?>()

    override fun exec(command: String, stdin: ByteArray?): ShellResult {
        commands += command
        stdins += stdin
        return handler(command, stdin)
    }
}

private class FakeAccessibility(private val fail: Boolean = false) : AccessibilityControl {
    var disabled = false
    override fun disable() {
        if (fail) throw IllegalStateException("accessibility stuck")
        disabled = true
    }
}

private fun sha256Hex(bytes: ByteArray): String =
    MessageDigest.getInstance("SHA-256").digest(bytes)
        .joinToString("") { (it.toInt() and 0xff).toString(16).padStart(2, '0') }

internal val fastConfig = DeployConfig(startWaitAttempts = 2, startWaitMs = 0L, sleeper = {})

internal fun successShell(artifacts: List<Artifact>, failKillPid: Long? = null, badDigest: Boolean = false): FakeShell {
    val byName = artifacts.associateBy { it.remoteName }
    var starts = 0
    return FakeShell { cmd, _ ->
        when {
            cmd.startsWith("d=") ->
                if (cmd.contains("/data/local/tmp")) ShellResult(1)
                else ShellResult(0, stdout = "/data/local/tmp/.droidmux\n")
            cmd.startsWith("chmod 700 ") || cmd.startsWith("chmod 755 ") -> ShellResult(0)
            cmd.startsWith("cat > ") -> ShellResult(0)
            cmd.startsWith("sha256sum ") -> {
                val match = byName.entries.firstOrNull { cmd.contains(it.key) }
                val digest = if (badDigest || match == null) "deadbeef" else sha256Hex(match.value.bytes)
                ShellResult(0, stdout = "$digest  /ignored\n")
            }
            cmd.startsWith("nohup ") -> {
                starts++
                ShellResult(0, stdout = "${1000L + starts}\n")
            }
            cmd.startsWith("kill -0 ") ->
                if (failKillPid != null && cmd == "kill -0 $failKillPid") ShellResult(1) else ShellResult(0)
            else -> ShellResult(0)
        }
    }
}

internal fun testSuccessPath() {
    val artifacts = listOf(
        Artifact("daemon.bin", "daemon-bytes".toByteArray()),
        Artifact("tunnel.bin", "tunnel-bytes".toByteArray(), args = listOf("--url", "ws://x/y"), mode = "700"),
    )
    val shell = successShell(artifacts)
    val accessibility = FakeAccessibility()
    val result = Deployer(shell, accessibility, fastConfig).deploy(artifacts)

    check(result is DeployResult.Success, "expected success, got $result")
    result as DeployResult.Success
    check(result.dir == "/data/local/tmp/.droidmux", "unexpected dir ${result.dir}")
    check(result.pids == mapOf("daemon.bin" to 1001L, "tunnel.bin" to 1002L), "unexpected pids ${result.pids}")
    check(accessibility.disabled, "accessibility was not disabled")
    check(shell.commands.first().contains("/data/local/tmp/.droidmux"), "first path candidate not tried")
    check(shell.commands[1].contains("\${TMPDIR:-/data/local/tmp}/.droidmux"), "TMPDIR candidate not tried")
    check(shell.commands[2].contains("\$HOME/.local/.droidmux"), "HOME fallback candidate not tried")
    check(shell.commands.none { it.startsWith("rm -f ") || (it.startsWith("kill ") && !it.startsWith("kill -0 ")) || it.startsWith("rmdir ") }, "unexpected rollback commands")

    val catIdx = shell.commands.indexOfFirst { it.startsWith("cat > ") }
    check(catIdx >= 0 && shell.stdins[catIdx]!!.contentEquals("daemon-bytes".toByteArray()), "daemon bytes not sent via stdin")
    val nohupTunnel = shell.commands.first { it.startsWith("nohup ") && it.contains("tunnel.bin") }
    check(nohupTunnel.contains("'--url' 'ws://x/y'"), "tunnel args not quoted: $nohupTunnel")
    check(shell.commands.any { it.startsWith("chmod 700 '/data/local/tmp/.droidmux/tunnel.bin'") }, "tunnel mode not applied")
}

internal fun testPathFailure() {
    val shell = FakeShell { _, _ -> ShellResult(1, stderr = "denied") }
    val accessibility = FakeAccessibility()
    val artifacts = listOf(Artifact("daemon.bin", byteArrayOf(1)))
    val result = Deployer(shell, accessibility, fastConfig).deploy(artifacts)

    check(result is DeployResult.Failure && result.stage == Stage.PATH, "expected PATH failure, got $result")
    check((result as DeployResult.Failure).rolledBack, "expected clean rollback")
    check(shell.commands.size == 3, "expected only candidate probes, got ${shell.commands}")
    check(!accessibility.disabled, "accessibility should stay enabled on failure")
}

internal fun testVerifyFailure() {
    val artifacts = listOf(
        Artifact("daemon.bin", "daemon-bytes".toByteArray()),
        Artifact("tunnel.bin", "tunnel-bytes".toByteArray()),
    )
    val shell = successShell(artifacts, badDigest = true)
    val accessibility = FakeAccessibility()
    val result = Deployer(shell, accessibility, fastConfig).deploy(artifacts)

    check(result is DeployResult.Failure && result.stage == Stage.VERIFY, "expected VERIFY failure, got $result")
    check((result as DeployResult.Failure).rolledBack, "expected clean rollback")
    check(shell.commands.any { it.startsWith("rm -f ") && it.contains("daemon.bin") }, "rollback did not remove daemon")
    check(shell.commands.none { it.startsWith("nohup ") }, "start must not run after verify failure")
    check(shell.commands.none { it.startsWith("kill ") }, "no pids to kill")
    check(!accessibility.disabled, "accessibility should stay enabled on failure")
}

internal fun testStartFailureRollsBack() {
    val artifacts = listOf(
        Artifact("daemon.bin", "daemon-bytes".toByteArray()),
        Artifact("tunnel.bin", "tunnel-bytes".toByteArray()),
    )
    val shell = successShell(artifacts, failKillPid = 1002L)
    val accessibility = FakeAccessibility()
    val result = Deployer(shell, accessibility, fastConfig).deploy(artifacts)

    check(result is DeployResult.Failure && result.stage == Stage.START, "expected START failure, got $result")
    check((result as DeployResult.Failure).rolledBack, "expected clean rollback")
    check(shell.commands.contains("kill 1001 1002 2>/dev/null || true"), "rollback did not kill pids: ${shell.commands}")
    check(shell.commands.any { it.startsWith("rm -f ") && it.contains("daemon.bin") && it.contains("tunnel.bin") }, "rollback did not remove files")
    check(!accessibility.disabled, "accessibility should stay enabled on failure")
}

internal fun testAccessibilityFailureRollsBack() {
    val artifacts = listOf(Artifact("daemon.bin", "daemon-bytes".toByteArray()))
    val shell = successShell(artifacts)
    val accessibility = FakeAccessibility(fail = true)
    val result = Deployer(shell, accessibility, fastConfig).deploy(artifacts)

    check(result is DeployResult.Failure && result.stage == Stage.ACCESSIBILITY, "expected ACCESSIBILITY failure, got $result")
    check((result as DeployResult.Failure).rolledBack, "expected clean rollback")
    check(shell.commands.contains("kill 1001 2>/dev/null || true"), "rollback did not kill pid")
    check(shell.commands.any { it.startsWith("rm -f ") }, "rollback did not remove files")
    check(!accessibility.disabled, "accessibility flag should remain false")
}

internal fun testValidation() {
    val shell = FakeShell { _, _ -> ShellResult(0) }
    val accessibility = FakeAccessibility()
    val deployer = Deployer(shell, accessibility, fastConfig)
    val cases = listOf(
        "empty list" to emptyList(),
        "traversal name" to listOf(Artifact("../x", byteArrayOf(1))),
        "slash name" to listOf(Artifact("a/b", byteArrayOf(1))),
        "empty bytes" to listOf(Artifact("a.bin", ByteArray(0))),
        "duplicate name" to listOf(Artifact("a.bin", byteArrayOf(1)), Artifact("a.bin", byteArrayOf(2))),
        "bad mode" to listOf(Artifact("a.bin", byteArrayOf(1), mode = "99")),
    )
    for ((label, artifacts) in cases) {
        val result = deployer.deploy(artifacts)
        check(result is DeployResult.Failure && result.stage == Stage.VALIDATE, "$label: expected VALIDATE failure, got $result")
    }
    check(shell.commands.isEmpty(), "validation must not execute shell commands")
    check(!accessibility.disabled, "validation must not touch accessibility")
}

fun main() {
    testSuccessPath()
    testPathFailure()
    testVerifyFailure()
    testStartFailureRollsBack()
    testAccessibilityFailureRollsBack()
    testValidation()
    println("DeployerTest: all checks passed")
}
