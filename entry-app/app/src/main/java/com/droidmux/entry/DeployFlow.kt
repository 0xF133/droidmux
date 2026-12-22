package com.droidmux.entry

import android.content.Context
import android.os.Build
import com.flyfishxu.kadb.Kadb
import com.flyfishxu.kadb.mdns.KadbMdnsAndroid
import kotlinx.coroutines.runBlocking

data class AgentConfig(
    val url: String,
    val deviceId: String,
    val psk: String = "",
    val token: String = "",
    val replayWindow: String = "",
    val strict: Boolean = false,
    val tunnelUrl: String = "",
    val tunnelId: String = "",
    val tunnelToken: String = "",
    val tunnelTarget: String = EntryConfig.DEFAULT_TUNNEL_TARGET,
)

data class FlowOptions(
    val manualCode: String = "",
    val manualPairAddr: String = "",
    val manualConnectAddr: String = "",
    val waitCaptureMs: Long = 120_000,
    val connectTimeoutMs: Int = 5_000,
    val socketTimeoutMs: Int = 30_000,
    val reusePairedHost: Boolean = false,
    val onPairingNeeded: (() -> Unit)? = null,
)

sealed interface FlowResult {
    data class Success(val dir: String, val pids: Map<String, Long>) : FlowResult
    data class Failure(val message: String) : FlowResult
}

/**
 * Wireless-debugging pairing -> ADB shell -> [Deployer] orchestration.
 * Runs on a background thread; [log] may be called from that thread.
 */
class DeployFlow(
    private val context: Context,
    private val log: (String) -> Unit,
) {
    fun run(config: AgentConfig, options: FlowOptions): FlowResult {
        val mdns = KadbMdnsAndroid(context).apply { start() }
        var kadb: Kadb? = null
        try {
            var shellKadb: Kadb? = null
            if (options.reusePairedHost && probePaired(mdns, options)) {
                log("检测到已配对主机，尝试直接连接 ...")
                val (existing, err) = connectShell(mdns, "", options)
                if (existing != null) {
                    shellKadb = existing
                } else {
                    log("已配对直连失败，回退配对: ${err ?: "未知错误"}")
                }
            }
            if (shellKadb == null) {
                options.onPairingNeeded?.invoke()
                val pairing = when (val r = waitForPairing(mdns, options)) {
                    is PairingResult.Ready -> r
                    is PairingResult.Missing -> return FlowResult.Failure(r.reason)
                }
                log("配对 ${pairing.endpoint} ...")
                try {
                    runBlocking { Kadb.pair(pairing.endpoint.host, pairing.endpoint.port, pairing.code) }
                } catch (e: Exception) {
                    return FlowResult.Failure("配对失败: ${msg(e)}")
                }
                log("配对成功，连接 shell ...")
                val (connected, err) = connectShell(mdns, pairing.endpoint.host, options)
                shellKadb = connected ?: return FlowResult.Failure("连接失败: ${err ?: "未知错误"}")
            }
            kadb = shellKadb

            val artifact = agentArtifact(config)
            log("部署 ${artifact.remoteName} (${artifact.bytes.size} bytes) ...")
            val result = Deployer(KadbShell(shellKadb), ServiceAccessibilityControl(context))
                .deploy(listOf(artifact))
            return when (result) {
                is DeployResult.Success -> {
                    log("部署完成: ${result.dir} pids=${result.pids}")
                    FlowResult.Success(result.dir, result.pids)
                }
                is DeployResult.Failure -> FlowResult.Failure(
                    "部署失败[${result.stage}]: ${result.message} (rollback=${result.rolledBack}" +
                        (result.rollbackError?.let { ", $it" } ?: "") + ")",
                )
            }
        } catch (e: Exception) {
            return FlowResult.Failure("异常: ${msg(e)}")
        } finally {
            runCatching { kadb?.close() }
            runCatching { mdns.close() }
        }
    }

    private sealed interface PairingResult {
        data class Ready(val code: String, val endpoint: Endpoint) : PairingResult
        data class Missing(val reason: String) : PairingResult
    }

    private fun waitForPairing(mdns: KadbMdnsAndroid, options: FlowOptions): PairingResult {
        var code = options.manualCode.trim().ifEmpty { null }
        var endpoint = Endpoint.parse(options.manualPairAddr)
        if (code == null || endpoint == null) {
            log("等待配对码：请在无线调试页面打开“使用配对码配对设备”")
            val deadline = System.currentTimeMillis() + options.waitCaptureMs
            while (System.currentTimeMillis() < deadline) {
                if (code == null) code = PairingCapture.code
                if (endpoint == null) {
                    endpoint = PairingCapture.pairing
                        ?: mdnsPair(mdns)
                        ?: Endpoint.parse(options.manualPairAddr)
                }
                if (code != null && endpoint != null) break
                Thread.sleep(WAIT_POLL_MS)
            }
        }
        val readyCode = code ?: return PairingResult.Missing("未读取到配对码")
        val readyEndpoint = endpoint ?: return PairingResult.Missing("未发现配对端口")
        return PairingResult.Ready(readyCode, readyEndpoint)
    }

    private fun connectCandidates(
        mdns: KadbMdnsAndroid,
        pairHost: String,
        options: FlowOptions,
    ): List<Endpoint> = buildList {
        Endpoint.parse(options.manualConnectAddr)?.let(::add)
        PairingCapture.connect?.let(::add)
        mdnsConnect(mdns, pairHost)?.let(::add)
    }.distinct()

    private fun connectShell(
        mdns: KadbMdnsAndroid,
        pairHost: String,
        options: FlowOptions,
    ): Pair<Kadb?, String?> {
        var lastErr = "未发现连接端口"
        val deadline = System.currentTimeMillis() + CONNECT_WAIT_MS
        while (System.currentTimeMillis() < deadline) {
            for (ep in connectCandidates(mdns, pairHost, options)) {
                val (kadb, err) = tryConnect(
                    ep, options.connectTimeoutMs, options.socketTimeoutMs,
                )
                if (kadb != null) return kadb to null
                lastErr = "$ep: $err"
                if (System.currentTimeMillis() >= deadline) break
            }
            if (System.currentTimeMillis() < deadline) Thread.sleep(CONNECT_POLL_MS)
        }
        return null to lastErr
    }

    /** Short probe using the persisted host key; avoids re-pairing after reboot. */
    private fun probePaired(mdns: KadbMdnsAndroid, options: FlowOptions): Boolean {
        val deadline = System.currentTimeMillis() + REUSE_PROBE_MS
        val tried = mutableSetOf<Endpoint>()
        while (System.currentTimeMillis() < deadline) {
            for (ep in connectCandidates(mdns, "", options)) {
                if (!tried.add(ep)) continue
                val (kadb, _) = tryConnect(ep, PROBE_CONNECT_TIMEOUT_MS, PROBE_SOCKET_TIMEOUT_MS)
                if (kadb != null) {
                    runCatching { kadb.close() }
                    return true
                }
            }
            Thread.sleep(REUSE_POLL_MS)
        }
        return false
    }

    private fun tryConnect(ep: Endpoint, connectTimeoutMs: Int, socketTimeoutMs: Int): Pair<Kadb?, String?> {
        var kadb: Kadb? = null
        return try {
            kadb = Kadb.create(
                ep.host,
                ep.port,
                connectTimeout = connectTimeoutMs,
                socketTimeout = socketTimeoutMs,
            )
            val r = kadb.shell("id")
            val out = r.allOutput.trim()
            if (r.exitCode == 0 && out.contains(SHELL_UID)) {
                log("shell 就绪 ($ep): ${out.take(80)}")
                kadb to null
            } else {
                kadb.close()
                null to "id 校验失败: $out"
            }
        } catch (e: Exception) {
            runCatching { kadb?.close() }
            null to msg(e)
        }
    }

    private fun agentArtifact(config: AgentConfig): Artifact {
        val bytes = context.assets.open(AGENT_ASSET).use { it.readBytes() }
        val args = buildList {
            add("-supervise")
            add("-url"); add(config.url)
            add("-device-id"); add(config.deviceId)
            add("-model"); add(Build.MODEL)
            add("-android-version"); add(Build.VERSION.RELEASE)
            add("-heartbeat"); add("30s")
            if (config.psk.isNotEmpty()) { add("-psk"); add(config.psk) }
            if (config.token.isNotEmpty()) { add("-device-token"); add(config.token) }
            add("-lock-file"); add("{dir}/agent.lock")
            if (config.replayWindow.isNotBlank()) { add("-replay-window"); add(config.replayWindow) }
            if (config.tunnelUrl.isNotBlank()) {
                add("-tunnel-url"); add(config.tunnelUrl)
                if (config.tunnelId.isNotBlank()) { add("-tunnel-id"); add(config.tunnelId) }
                if (config.tunnelToken.isNotBlank()) { add("-tunnel-token"); add(config.tunnelToken) }
                add("-tunnel-target"); add(config.tunnelTarget.ifBlank { EntryConfig.DEFAULT_TUNNEL_TARGET })
            }
            if (config.strict) add("-strict")
        }
        return Artifact(AGENT_ASSET, bytes, args)
    }

    private fun mdnsPair(mdns: KadbMdnsAndroid): Endpoint? =
        mdns.state.value.pairDevices.firstOrNull()?.let { Endpoint(it.host, it.port) }

    private fun mdnsConnect(mdns: KadbMdnsAndroid, host: String): Endpoint? {
        val list = mdns.state.value.connectDevices
        val ep = list.firstOrNull { it.host == host } ?: list.firstOrNull() ?: return null
        return Endpoint(ep.host, ep.port)
    }

    private fun msg(e: Throwable): String = e.message?.takeIf { it.isNotBlank() } ?: e.javaClass.simpleName

    private companion object {
        const val AGENT_ASSET = "droidmux-agent"
        const val SHELL_UID = "uid=2000(shell)"
        const val WAIT_POLL_MS = 100L
        const val CONNECT_WAIT_MS = 30_000L
        const val CONNECT_POLL_MS = 1_000L
        const val REUSE_PROBE_MS = 4_000L
        const val REUSE_POLL_MS = 300L
        const val PROBE_CONNECT_TIMEOUT_MS = 3_000
        const val PROBE_SOCKET_TIMEOUT_MS = 5_000
    }
}
