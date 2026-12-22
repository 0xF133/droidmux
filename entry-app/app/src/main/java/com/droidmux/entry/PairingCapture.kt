package com.droidmux.entry

data class Endpoint(val host: String, val port: Int) {
    override fun toString() = "$host:$port"

    companion object {
        fun parse(text: String): Endpoint? {
            val s = text.trim()
            if (s.isEmpty()) return null
            val idx = s.lastIndexOf(':')
            if (idx <= 0 || idx == s.length - 1) return null
            val host = s.substring(0, idx).trim().removeSurrounding("[", "]")
            val port = s.substring(idx + 1).trim().toIntOrNull() ?: return null
            if (host.isEmpty() || port !in 1..65535) return null
            return Endpoint(host, port)
        }
    }
}

/** Parses pairing dialog / wireless-debugging settings text exposed by accessibility. */
object PairingParser {
    private val endpointRe = Regex("((?:\\d{1,3}\\.){3}\\d{1,3}):(\\d{1,5})")
    private val ipRe = Regex("(?<![\\d.])((?:\\d{1,3}\\.){3}\\d{1,3})(?![\\d.])")
    private val portRe = Regex("(?<!\\d)(\\d{4,5})(?!\\d)")
    private val codeRe = Regex("(?<![0-9.])(\\d{6})(?![0-9.])")
    private val spacedCodeRe = Regex("(?<!\\d)(\\d{3})[ -](\\d{3})(?!\\d)")
    private val standaloneSpacedCodeRe = Regex("^\\d{3}[ -]\\d{3}$")

    data class Result(val code: String?, val endpoint: Endpoint?)

    fun parse(texts: Collection<String>): Result {
        val joined = texts.joinToString("\n")
        val lower = joined.lowercase()
        val wireless = lower.contains("wireless debugging") || lower.contains("pairing") ||
            lower.contains("pair device") || lower.contains("无线调试") || lower.contains("配对")
        if (!wireless) return Result(null, null)
        return Result(extractCode(texts), extractEndpoint(joined))
    }

    private fun extractCode(texts: Collection<String>): String? {
        for (t in texts) {
            val s = t.trim()
            if (s.length == 6 && s.all(Char::isDigit)) return s
            if (standaloneSpacedCodeRe.matches(s)) return s.filter(Char::isDigit)
        }
        val codeTexts = texts.filter {
            val l = it.lowercase()
            l.contains("code") || l.contains("码") || l.contains("pair") || l.contains("配对")
        }
        for (t in codeTexts) {
            codeRe.find(t)?.let { return it.groupValues[1] }
            spacedCodeRe.find(t)?.let { return it.groupValues[1] + it.groupValues[2] }
        }
        return null
    }

    private fun extractEndpoint(joined: String): Endpoint? {
        endpointRe.findAll(joined).forEach { m ->
            val host = m.groupValues[1]
            val port = m.groupValues[2].toIntOrNull()
            if (validIpv4(host) && port != null && port in 1..65535) return Endpoint(host, port)
        }
        val ip = ipRe.find(joined)?.groupValues?.get(1)?.takeIf(::validIpv4) ?: return null
        val port = portRe.findAll(joined).mapNotNull { it.groupValues[1].toIntOrNull() }
            .firstOrNull { it in 1..65535 } ?: return null
        return Endpoint(ip, port)
    }

    private fun validIpv4(s: String): Boolean =
        s.split('.').let { parts -> parts.size == 4 && parts.all { p -> p.toIntOrNull()?.let { it in 0..255 } == true } }
}

/** Shared between the accessibility service and the deploy flow. */
object PairingCapture {
    @Volatile var code: String? = null
        private set
    @Volatile var pairing: Endpoint? = null
        private set
    @Volatile var connect: Endpoint? = null
        private set

    fun consume(texts: Collection<String>) {
        val r = PairingParser.parse(texts)
        if (r.code == null && r.endpoint == null) return
        synchronized(this) {
            if (r.code != null) {
                code = r.code
                if (r.endpoint != null) {
                    if (connect == r.endpoint) connect = null
                    pairing = r.endpoint
                }
            } else if (r.endpoint != null) {
                if (pairing != r.endpoint) connect = r.endpoint
            }
        }
    }

    fun reset() {
        synchronized(this) {
            code = null
            pairing = null
            connect = null
        }
    }
}
