package com.droidmux.entry

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class EntryUnitTest {
    @Test fun successPath() = testSuccessPath()
    @Test fun pathFailure() = testPathFailure()
    @Test fun verifyFailure() = testVerifyFailure()
    @Test fun startFailureRollsBack() = testStartFailureRollsBack()
    @Test fun accessibilityFailureRollsBack() = testAccessibilityFailureRollsBack()
    @Test fun validation() = testValidation()

    @Test fun dirPlaceholderExpandedInArgs() {
        val artifacts = listOf(Artifact("agent.bin", byteArrayOf(1), args = listOf("-lock-file", "{dir}/agent.lock")))
        val shell = successShell(artifacts)
        val result = Deployer(shell, null, fastConfig).deploy(artifacts)
        assertTrue(result is DeployResult.Success)
        val cmd = shell.commands.first { it.startsWith("nohup ") }
        assertTrue(cmd.contains("'/data/local/tmp/.droidmux/agent.lock'"))
    }

    @Test fun parsePairingDialog() {
        val r = PairingParser.parse(listOf("Pair device with pairing code", "123456", "192.168.1.20:37123"))
        assertEquals("123456", r.code)
        assertEquals(Endpoint("192.168.1.20", 37123), r.endpoint)
    }

    @Test fun parseSpacedPairingCode() {
        val r = PairingParser.parse(listOf("Pairing code: 123 456", "192.168.1.20:37123"))
        assertEquals("123456", r.code)
    }

    @Test fun parseWirelessDebuggingSettings() {
        val r = PairingParser.parse(listOf("Wireless debugging", "IP address & Port", "192.168.1.20:37000"))
        assertNull(r.code)
        assertEquals(Endpoint("192.168.1.20", 37000), r.endpoint)
    }

    @Test fun ignoreUnrelatedScreen() {
        val r = PairingParser.parse(listOf("Order 123456", "1.2.3.4:80", "Settings"))
        assertNull(r.code)
        assertNull(r.endpoint)
    }

    @Test fun entryConfigValidation() {
        assertTrue(EntryConfig(url = "ws://host:8080/ws/device", deviceId = "dev").validationError() == null)
        assertTrue(EntryConfig(url = "http://x", deviceId = "dev").validationError() != null)
        assertTrue(EntryConfig(url = "ws://x", deviceId = "").validationError() != null)
        assertTrue(
            EntryConfig(url = "ws://x", deviceId = "dev", strict = true).validationError() != null,
        )
        val ok = EntryConfig(
            url = "wss://x/ws/device", deviceId = "dev", psk = "p", token = "t", strict = true,
            tunnelUrl = "wss://t/ws/tunnel", tunnelToken = "tt",
        )
        assertTrue(ok.validationError() == null)
        val badTunnel = ok.copy(tunnelUrl = "ws://t/ws/tunnel")
        assertTrue(badTunnel.validationError() != null)
        val mapped = ok.copy(tunnelTarget = "").toAgentConfig()
        assertEquals("127.0.0.1:5555", mapped.tunnelTarget)
        assertEquals("wss://t/ws/tunnel", mapped.tunnelUrl)
        assertEquals("tt", mapped.tunnelToken)
        assertTrue(mapped.strict)
    }

    @Test fun captureSeparatesPairingAndConnect() {
        PairingCapture.reset()
        PairingCapture.consume(listOf("Wireless debugging", "192.168.1.20:37000"))
        PairingCapture.consume(listOf("Pair device with pairing code", "654321", "192.168.1.20:37123"))
        assertEquals("654321", PairingCapture.code)
        assertEquals(Endpoint("192.168.1.20", 37123), PairingCapture.pairing)
        assertEquals(Endpoint("192.168.1.20", 37000), PairingCapture.connect)
        PairingCapture.reset()
    }
}
