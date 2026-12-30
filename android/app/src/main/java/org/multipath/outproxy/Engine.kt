package org.multipath.outproxy

import android.content.pm.PackageManager
import android.net.LocalSocket
import android.net.LocalSocketAddress
import android.net.VpnService
import android.os.Build
import android.os.ParcelFileDescriptor
import android.os.SystemClock
import android.system.Os
import android.system.OsConstants
import android.util.Base64
import org.json.JSONObject
import java.io.File
import java.net.HttpURLConnection
import java.net.URL
import java.util.concurrent.RejectedExecutionException
import java.util.concurrent.ScheduledExecutorService
import java.util.concurrent.ScheduledFuture
import java.util.concurrent.TimeUnit

internal class Engine(
    private val svc: VpnService,
    private val worker: ScheduledExecutorService,
    private val settings: ConnectionSettings,
    private val onFatal: () -> Unit,
) {
    private val binDir = File(svc.applicationInfo.nativeLibraryDir)
    private val dataDir = File(svc.filesDir, "i2pd")
    private val sockPath = File(svc.filesDir, "tun.sock").absolutePath

    private var tun: ParcelFileDescriptor? = null
    private val procs = mutableMapOf<String, Process>()
    private val restarts = mutableMapOf<String, Int>()
    private val startedAt = mutableMapOf<String, Long>()
    private val retryAfter = mutableMapOf<String, Long>()

    @Volatile
    private var running = false
    @Volatile
    private var cancelled = false
    @Volatile
    private var handoffSocket: LocalSocket? = null
    @Volatile
    private var monitor: ScheduledFuture<*>? = null
    private var pollErrorLogged = false
    private var nextPollAt = 0L
    private var networkAvailable = true
    private var pingId = 0L
    private var pingTimer: ScheduledFuture<*>? = null

    val isBlocking: Boolean get() = !running && !cancelled && tun != null

    val isRunning: Boolean get() = running && !cancelled

    private val plan = ChannelPlan(settings)
    private var groupCount = plan.initialCount
    private val links get() = plan.width * groupCount
    private val external = settings.externalRouter
    private val expectedTunnels get() = if (external) links else settings.links * 5
    private val processNames get() = buildList {
        if (!external) add(I2PD)
        addAll(plan.workers(groupCount))
        add(MUX)
    }
    private data class SamReport(val ready: Int, val reachable: Boolean, val error: String?)
    private val samReports = mutableMapOf<String, SamReport>()

    fun start() {
        if (cancelled) return
        running = true
        restarts.clear()
        retryAfter.clear()
        groupCount = plan.initialCount
        samReports.clear()
        nextPollAt = 0L
        StatusBus.update {
            Status(phase = if (networkAvailable) Phase.STARTING else Phase.WAITING, links = links, expectedTunnels = expectedTunnels,
                startedAt = System.currentTimeMillis(), external = external,
                adaptiveLimit = if (settings.adaptive) settings.links else 0)
        }
        try {
            require(Settings.isValidAddress(settings.serverAddress)) { svc.getString(R.string.err_no_address) }
            killStale()
            prepareFiles()
            if (!running) return
            if (tun == null) tun = establish()
            startAll()
            if (!running) return
            monitor = worker.scheduleWithFixedDelay({
                if (running) {
                    try {
                        if (networkAvailable) checkProcesses()
                        val now = SystemClock.elapsedRealtime()
                        if (running && !external && now >= nextPollAt) {
                            pollI2pd()
                            nextPollAt = now + if (StatusBus.status.phase == Phase.READY) 10_000 else 2000
                        }
                    } catch (e: Exception) {
                        if (running) fail(e.message ?: e.toString())
                    }
                }
            }, 2, 2, TimeUnit.SECONDS)
        } catch (e: Exception) {
            if (cancelled) return
            StatusBus.log("app", "start failed: $e")
            fail(e.message ?: e.toString())
        }
    }

    fun requestStop() {
        cancelled = true
        running = false
        monitor?.cancel(false)
        try { handoffSocket?.close() } catch (_: Exception) {}
    }

    fun stop() {
        val hadResources = running || synchronized(procs) { procs.isNotEmpty() } || tun != null
        requestStop()
        if (!hadResources) return
        StatusBus.update { it.copy(phase = Phase.STOPPING) }
        stopProcesses()
        try { tun?.close() } catch (_: Exception) {}
        tun = null
        StatusBus.update {
            Status(phase = Phase.STOPPED, links = links, expectedTunnels = expectedTunnels, external = external)
        }
    }

    private fun fail(msg: String) {
        if (cancelled) return
        if (tun == null) {
            stop()
            StatusBus.update { it.copy(phase = Phase.ERROR, error = msg) }
            onFatal()
            return
        }
        running = false
        monitor?.cancel(false)
        stopProcesses()
        StatusBus.update { it.withoutMux().copy(phase = Phase.BLOCKED, error = msg) }
    }

    private fun stopProcesses() {
        pingTimer?.cancel(false)
        stopWorkers(processNames)
    }

    private fun stopWorkers(names: List<String>) {
        val processes = synchronized(procs) { names.asReversed().mapNotNull { procs.remove(it) } }
        for (p in processes) try { p.destroy() } catch (_: Exception) {}
        for (p in processes) stopProcess(p)
        for (name in names) {
            samReports.remove(name)
            restarts.remove(name)
            startedAt.remove(name)
            retryAfter.remove(name)
        }
    }

    fun networkChanged(available: Boolean) {
        if (networkAvailable == available) return
        networkAvailable = available
        if (!running || cancelled) return
        StatusBus.update { s ->
            val next = if (available) s else s.withoutMux()
            next.copy(phase = phaseOf(next))
        }
    }


    private fun prepareFiles() {
        dataDir.mkdirs()
        File(dataDir, "tunnels.d").mkdirs()
        val versionMark = File(dataDir, ".assets-version")
        val version = svc.packageManager.getPackageInfo(svc.packageName, 0).let {
            @Suppress("DEPRECATION") it.versionCode.toString()
        } + ":" + svc.packageManager.getPackageInfo(svc.packageName, 0).lastUpdateTime
        if (!versionMark.exists() || versionMark.readText() != version) {
            File(dataDir, "certificates").deleteRecursively()
            copyAssets("certificates", File(dataDir, "certificates"))
            svc.assets.open("multipath.cfg").use { i -> File(dataDir, "multipath.cfg").outputStream().use { i.copyTo(it) } }
            versionMark.writeText(version)
        }
        File(dataDir, "i2pd.conf").writeText(i2pdConf())
        File(dataDir, "tunnels.conf").writeText(tunnelsConf())
    }

    private fun copyAssets(path: String, dst: File) {
        val children = svc.assets.list(path) ?: emptyArray()
        if (children.isEmpty()) {
            dst.parentFile?.mkdirs()
            svc.assets.open(path).use { i -> dst.outputStream().use { i.copyTo(it) } }
            return
        }
        dst.mkdirs()
        for (c in children) copyAssets("$path/$c", File(dst, c))
    }

    private fun i2pdConf() = """
        |loglevel = warn
        |ipv4 = true
        |ipv6 = true
        |bandwidth = X
        |notransit = true
        |floodfill = false
        |
        |[http]
        |enabled = true
        |address = 127.0.0.1
        |port = ${settings.webPort}
        |auth = true
        |user = app
        |pass = ${settings.webPassword}
        |
        |[httpproxy]
        |enabled = false
        |[socksproxy]
        |enabled = false
        |[sam]
        |enabled = false
        |[bob]
        |enabled = false
        |[i2cp]
        |enabled = false
        |[i2pcontrol]
        |enabled = false
        |[upnp]
        |enabled = false
        |[nettime]
        |enabled = false
        |
        |[reseed]
        |verify = true
        |
        |[limits]
        |transittunnels = 0
        |
        |[persist]
        |profiles = true
        |addressbook = false
        |""".trimMargin()

    private fun tunnelsConf(): String {
        val dest = settings.serverAddress
        val hops = settings.hops
        val variance = if (hops > 1) -1 else 0
        // Reloading these transient destinations would break live streams.
        // Idle unused pools in place and wake them on the next TCP accept.
        val idle = if (settings.adaptive) "i2cp.closeIdleTime = 180000\n" else ""
        return (1..settings.links).joinToString("\n") { i ->
            """
            |[o$i]
            |type = client
            |address = 127.0.0.1
            |port = ${settings.basePort + i - 1}
            |destination = $dest
            |destinationport = 1337
            |keys = transient-o$i
            |inbound.quantity = 3
            |outbound.quantity = 2
            |inbound.length = $hops
            |outbound.length = $hops
            |inbound.lengthVariance = $variance
            |outbound.lengthVariance = $variance
            |i2p.streaming.maxResends = 3
            |i2p.streaming.initialAckDelay = 200
            |i2p.streaming.maxWindowSize = 512
            |i2p.streaming.answerPings = true
            |crypto.ratchet.inboundTags = 2400
            |""".trimMargin() + "\n" + idle
        }
    }


    private fun establish(): ParcelFileDescriptor {
        val b = svc.Builder()
            .setSession(svc.getString(R.string.app_name))
            .setMtu(settings.mtu)
            .addAddress("10.77.0.2", 30)
            .addRoute("0.0.0.0", 0)
            .addAddress("fd77:77::2", 126)
            .addRoute("::", 0)
            .addDnsServer(settings.dnsServer)
        if (Build.VERSION.SDK_INT >= 29) b.setMetered(settings.metered)
        try {
            b.addDisallowedApplication(svc.packageName)
        } catch (e: PackageManager.NameNotFoundException) {
            throw IllegalStateException(e)
        }
        for (pkg in (Settings.ROUTER_PACKAGES + settings.excludedApps).distinct().filter { it != svc.packageName }) {
            try {
                b.addDisallowedApplication(pkg)
            } catch (_: PackageManager.NameNotFoundException) {
            }
        }
        b.setConfigureIntent(MainActivity.pendingIntent(svc))
        return b.establish() ?: throw IllegalStateException(svc.getString(R.string.err_vpn_denied))
    }


    private fun startAll() {
        for (name in processNames) {
            if (!running) return
            startProcess(name)
        }
    }

    // The MUX retires a group only after its last session has drained.
    private fun resizeGroups(target: Int) {
        if (target !in 1..plan.groups.size || target == groupCount) return
        val old = plan.workers(groupCount)
        val next = plan.workers(target)
        groupCount = target
        StatusBus.log("app", "active groups: $groupCount, channels: $links/${settings.links}")
        if (old.size > next.size) {
            stopWorkers(old.drop(next.size))
        } else {
            for (name in next.drop(old.size)) {
                if (!running) return
                try {
                    startProcess(name)
                } catch (e: Exception) {
                    StatusBus.log("app", "$name start failed: $e")
                    if (!scheduleRetry(name, SystemClock.elapsedRealtime())) return
                }
            }
        }
    }

    private fun command(name: String): List<String> = when (name) {
        I2PD -> listOf(
            bin("libi2pd.so"),
            "--datadir=${dataDir.absolutePath}",
            "--conf=${File(dataDir, "i2pd.conf").absolutePath}",
            "--tunconf=${File(dataDir, "tunnels.conf").absolutePath}",
            "--tunnelsdir=${File(dataDir, "tunnels.d").absolutePath}",
            "--certsdir=${File(dataDir, "certificates").absolutePath}",
            "--pidfile=${File(dataDir, "i2pd.pid").absolutePath}",
            "--log=stdout",
        )
        MUX -> listOf(
            bin("libi2pmux.so"), "vpn",
            "-fd-sock", sockPath,
            "-upstream", plan.upstreams,
            "-mtu", settings.mtu.toString(),
        ) + if (settings.adaptive) listOf("-adaptive", "-sessions", "8") else emptyList()
        else -> {
            val group = plan.groups.single { it.sam == name || it.agg == name }
            if (name == group.sam) listOf(
                bin("libi2pmux.so"), "sam",
                "-sam", settings.samAddress,
                "-dest", settings.serverAddress,
                "-links", plan.width.toString(),
                "-listen-base", group.ports.first.toString(),
                "-hops", settings.hops.toString(),
                "-watch-stdin",
            ) else buildList {
                add(bin("libaggtunnel.so"))
                add("--cfg"); add(File(dataDir, "multipath.cfg").absolutePath)
                add("client")
                for (port in group.ports) { add("--tcp"); add("127.0.0.1:$port") }
                add("-p"); add("1081:${group.muxPort}")
                add("--tcp-link-filter"); add("none")
                add("-4"); add("-n")
            }
        }
    }

    private fun bin(name: String) = File(binDir, name).absolutePath

    private fun startProcess(name: String) {
        if (!running) return
        val p = ProcessBuilder(command(name))
            .directory(dataDir)
            .redirectErrorStream(true)
            .apply {
                if (settings.adaptive && name.startsWith("agg-tunnel-")) environment()["TOKIO_WORKER_THREADS"] = "2"
            }
            .start()
        synchronized(procs) { procs[name] = p }
        startedAt[name] = SystemClock.elapsedRealtime()
        Thread({ readOutput(name, p) }, "out-$name").start()
        try {
            if (name == MUX) sendTunFd()
        } catch (e: Exception) {
            p.destroyForcibly()
            throw e
        }
    }

    private fun readOutput(name: String, p: Process) {
        try {
            p.inputStream.bufferedReader().forEachLine { line ->
                if (line.startsWith("{") && (name == MUX || name.startsWith("sam-"))) {
                    val receivedAt = SystemClock.elapsedRealtime()
                    try {
                        worker.execute {
                            if (running && synchronized(procs) { procs[name] === p } && p.isAliveCompat()) {
                                if (name == MUX) onMuxStatus(line, receivedAt) else onSamStatus(name, line)
                            }
                        }
                    } catch (_: RejectedExecutionException) {}
                } else {
                    StatusBus.log(name, line)
                }
            }
        } catch (_: Exception) {
        }
    }

    private fun sendTunFd() {
        val fd = tun?.fileDescriptor ?: return
        val deadline = SystemClock.elapsedRealtime() + 20_000
        while (running) {
            try {
                LocalSocket().use { s ->
                    handoffSocket = s
                    if (!running) return
                    s.connect(LocalSocketAddress(sockPath, LocalSocketAddress.Namespace.FILESYSTEM))
                    s.soTimeout = 1000
                    s.setFileDescriptorsForSend(arrayOf(fd))
                    s.outputStream.write(1)
                    check(s.inputStream.read() == 1) { "TUN handoff was not acknowledged" }
                }
                return
            } catch (e: Exception) {
                if (!running) return
                if (SystemClock.elapsedRealtime() > deadline) throw IllegalStateException("i2pmux: $e")
                Thread.sleep(100)
            } finally {
                handoffSocket = null
            }
        }
    }

    private fun stopProcess(p: Process) {
        try {
            if (!p.waitFor(1500, TimeUnit.MILLISECONDS)) p.destroyForcibly()
        } catch (_: InterruptedException) {
            p.destroyForcibly()
            Thread.currentThread().interrupt()
        } catch (_: Exception) {
            p.destroyForcibly()
        }
    }

    private fun killStale() {
        val prefix = binDir.absolutePath
        File("/proc").listFiles { f -> f.name.all(Char::isDigit) }?.forEach { dir ->
            try {
                val cmd = File(dir, "cmdline").readText()
                if (cmd.startsWith(prefix)) {
                    Os.kill(dir.name.toInt(), OsConstants.SIGKILL)
                    StatusBus.log("app", "killed stale ${cmd.substringBefore('\u0000').substringAfterLast('/')}")
                }
            } catch (_: Exception) {
            }
        }
    }


    private fun checkProcesses() {
        val now = SystemClock.elapsedRealtime()
        for (name in processNames) {
            if (!running) return
            val p = synchronized(procs) { procs[name] }
            if (p?.isAliveCompat() == true) {
                if (now - (startedAt[name] ?: now) >= 60_000) restarts.remove(name)
                continue
            }
            if (!retryAfter.containsKey(name)) {
                if (p != null) {
                    StatusBus.log("app", "$name exited (${p.exitValue()})")
                    synchronized(procs) { procs.remove(name) }
                    markUnavailable(name)
                }
                if (!scheduleRetry(name, now)) return
            }
            if (now < (retryAfter[name] ?: now)) continue
            retryAfter.remove(name)
            try {
                startProcess(name)
            } catch (e: Exception) {
                if (!running) return
                StatusBus.log("app", "restart $name failed: $e")
                synchronized(procs) { procs.remove(name) }?.let {
                    it.destroyForcibly()
                    stopProcess(it)
                }
                if (!scheduleRetry(name, SystemClock.elapsedRealtime())) return
            }
        }
    }

    private fun Status.withoutMux() = copy(
        readySince = 0, streams = 0, rttMs = 0, readySessions = 0, totalSessions = 0,
        muxError = null, sampledAt = 0, upRate = null, downRate = null, pinging = false, pingResult = null,
    )

    private fun markUnavailable(name: String) {
        samReports.remove(name)
        val usable = hasTransport()
        StatusBus.update { s ->
            val base = if (name == MUX || !usable) s.withoutMux() else s
            val next = if (name == I2PD) base.copy(clientTunnels = 0, routers = 0) else base.withChannels()
            next.copy(phase = phaseOf(next))
        }
    }

    private fun hasTransport(): Boolean = synchronized(procs) {
        (external || procs[I2PD]?.isAliveCompat() == true) && plan.groups.take(groupCount).any {
            procs[it.agg]?.isAliveCompat() == true && (!external || procs[it.sam]?.isAliveCompat() == true)
        }
    }

    private fun Status.withChannels() = copy(
        links = this@Engine.links,
        expectedTunnels = this@Engine.expectedTunnels,
        clientTunnels = if (external) samReports.values.sumOf { it.ready } else clientTunnels,
        samReachable = samReports.values.any { it.reachable },
        linkError = samReports.values.firstNotNullOfOrNull { it.error },
    )

    private fun scheduleRetry(name: String, now: Long): Boolean {
        if (!running) return false
        val attempts = (restarts[name] ?: 0) + 1
        restarts[name] = attempts
        if (!settings.autoReconnect || attempts > 20) {
            // A failed optional group must not take working siblings down.
            if (name != MUX && name != I2PD && hasTransport()) {
                retryAfter[name] = if (settings.autoReconnect) now + 60_000L else Long.MAX_VALUE
                StatusBus.log("app", "$name unavailable, keeping healthy groups")
                return true
            }
            fail(svc.getString(if (settings.autoReconnect) R.string.err_crashing else R.string.err_process_stopped, name))
            return false
        }
        retryAfter[name] = now + minOf(1000L * attempts, 10_000L)
        StatusBus.log("app", "$name restart #$attempts scheduled")
        return true
    }

    private fun pollI2pd() {
        val html = try {
            val c = URL("http://127.0.0.1:${settings.webPort}/").openConnection() as HttpURLConnection
            c.connectTimeout = 1500
            c.readTimeout = 3000
            val token = Base64.encodeToString("app:${settings.webPassword}".toByteArray(), Base64.NO_WRAP)
            c.setRequestProperty("Authorization", "Basic $token")
            try { c.inputStream.bufferedReader().use { it.readText() } } finally { c.disconnect() }
        } catch (e: Exception) {
            if (e !is java.net.ConnectException && !pollErrorLogged) {
                pollErrorLogged = true
                StatusBus.log("app", "i2pd status: $e")
            }
            return
        }
        val routers = I2pdPage.routers(html)
        val tunnels = I2pdPage.clientTunnels(html)
        val rate = I2pdPage.successRate(html)
        if (!running) return
        StatusBus.update { s ->
            val next = s.copy(
                routers = routers ?: s.routers,
                clientTunnels = tunnels ?: s.clientTunnels,
                successRate = rate ?: s.successRate,
            )
            next.copy(phase = phaseOf(next))
        }
    }

    fun ping() {
        val status = StatusBus.status
        if (!isRunning || !networkAvailable || !status.canPing || status.pinging) return
        val mux = synchronized(procs) { procs[MUX] } ?: return
        val id = ++pingId
        pingTimer?.cancel(false)
        StatusBus.update { it.copy(pinging = true, pingResult = null) }
        try {
            mux.outputStream.write("ping $id\n".toByteArray())
            mux.outputStream.flush()
            pingTimer = worker.schedule({
                if (running && pingId == id && StatusBus.status.pinging) finishPing(svc.getString(R.string.ping_failed))
            }, 20, TimeUnit.SECONDS)
        } catch (_: java.io.IOException) {
            finishPing(svc.getString(R.string.ping_failed))
        }
    }

    private fun finishPing(message: String) {
        pingTimer?.cancel(false)
        StatusBus.update { it.copy(pinging = false, pingResult = message) }
        pingTimer = worker.schedule({
            if (running) StatusBus.update { it.copy(pingResult = null) }
        }, 30, TimeUnit.SECONDS)
    }

    private fun onMuxStatus(line: String, receivedAt: Long) {
        val j = try { JSONObject(line) } catch (_: Exception) { return }
        if (j.has("ping_id")) {
            if (j.optLong("ping_id") != pingId || !StatusBus.status.pinging) return
            val count = j.optInt("answered")
            val total = j.optInt("total_sessions")
            val message = if (count > 0) {
                svc.getString(R.string.ping_success, Texts.latency(svc, j.optLong("rtt_ms")), count, total)
            } else svc.getString(R.string.ping_no_reply, total)
            finishPing(message)
            return
        }
        if (!networkAvailable) return
        resizeGroups(j.optInt("active_groups", groupCount))
        if (!isRunning || !hasTransport()) return
        val state = j.optString("state")
        val up = j.optLong("up")
        val down = j.optLong("down")
        StatusBus.update { s ->
            val ready = state == "ready"
            val interval = receivedAt - s.sampledAt
            val comparable = s.sampledAt > 0 && interval in 1..10_000 && up >= s.up && down >= s.down
            val next = s.withChannels().copy(
                rttMs = j.optLong("rtt_ms"),
                readySessions = j.optInt("ready_sessions"),
                totalSessions = j.optInt("total_sessions"),
                muxError = j.optString("error_kind").ifEmpty { null },
                up = up, down = down, sampledAt = receivedAt,
                upRate = if (comparable) (up - s.up) * 1000 / interval else null,
                downRate = if (comparable) (down - s.down) * 1000 / interval else null,
                streams = j.optInt("streams"),
                readySince = if (ready) (if (s.readySince == 0L) System.currentTimeMillis() else s.readySince) else 0L,
                error = null,
            )
            next.copy(phase = phaseOf(next))
        }
    }

    private fun onSamStatus(name: String, line: String) {
        val j = try { JSONObject(line) } catch (_: Exception) { return }
        val err = j.optString("error").ifEmpty { null }
        if (err != null && err != samReports[name]?.error) StatusBus.log(name, err)
        samReports[name] = SamReport(j.optInt("ready").coerceIn(0, plan.width), j.optString("sam") == "ok", err)
        StatusBus.update { s ->
            val next = s.withChannels()
            next.copy(phase = phaseOf(next))
        }
    }

    private fun phaseOf(s: Status): Phase = when {
        !running -> s.phase
        !networkAvailable -> Phase.WAITING
        s.readySince > 0 -> Phase.READY
        external && !s.samReachable -> Phase.BOOTSTRAP
        !external && s.routers < 50 -> Phase.BOOTSTRAP
        external && s.clientTunnels == 0 -> Phase.TUNNELS
        !external && s.clientTunnels < links -> Phase.TUNNELS
        else -> Phase.HANDSHAKE
    }

    companion object {
        const val I2PD = "i2pd"
        const val MUX = "i2pmux"
    }
}

private fun Process.isAliveCompat(): Boolean = try {
    exitValue(); false
} catch (_: IllegalThreadStateException) {
    true
}
