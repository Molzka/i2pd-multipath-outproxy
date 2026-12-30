package org.multipath.outproxy

import android.content.Context
import java.util.Locale

object Texts {
    private val ru = Locale.forLanguageTag("ru")

    fun headline(c: Context, s: Status): String = c.getString(
        when (s.phase) {
            Phase.STOPPED -> R.string.phase_stopped
            Phase.STARTING -> R.string.phase_starting
            Phase.BOOTSTRAP -> if (s.external) R.string.phase_wait_router else R.string.phase_bootstrap
            Phase.TUNNELS -> R.string.phase_tunnels
            Phase.HANDSHAKE -> R.string.phase_handshake
            Phase.READY -> R.string.phase_ready
            Phase.STOPPING -> R.string.phase_stopping
            Phase.WAITING -> R.string.phase_waiting
            Phase.BLOCKED -> R.string.phase_blocked
            Phase.ERROR -> R.string.phase_error
        }
    )

    fun detail(c: Context, s: Status): String = when (s.phase) {
        Phase.BLOCKED -> c.getString(R.string.detail_blocked, s.error.orEmpty())
        Phase.WAITING -> c.getString(R.string.detail_waiting)
        Phase.STOPPED -> c.getString(R.string.detail_stopped)
        Phase.STARTING -> c.getString(if (s.external) R.string.detail_starting_ext else R.string.detail_starting)
        Phase.BOOTSTRAP -> if (s.external) c.getString(R.string.detail_sam_unreachable, Settings(c).samAddress)
            else c.getString(R.string.detail_bootstrap, s.routers)
        Phase.TUNNELS -> c.getString(if (s.external) R.string.detail_sam_links else R.string.detail_tunnels)
        Phase.HANDSHAKE -> c.getString(when (s.muxError) {
            "local_tunnel" -> R.string.detail_local_tunnel
            "outproxy_timeout" -> R.string.detail_timeout
            "outproxy_unavailable" -> R.string.detail_unavailable
            else -> R.string.detail_handshake
        }) + (s.linkError?.let { "\n" + c.getString(R.string.detail_last_error, it) } ?: "")
        Phase.READY -> c.getString(R.string.detail_ready, s.streams)
        Phase.STOPPING -> ""
        Phase.ERROR -> s.error ?: ""
    }

    fun routeProgress(c: Context, s: Status): String {
        // i2pd also counts service tunnels and tunnels being replaced.
        val path = if (s.external) c.getString(R.string.route_sam, s.clientTunnels, s.expectedTunnels)
            else c.getString(R.string.route_tunnels, s.clientTunnels)
        return if (s.totalSessions > 0) c.getString(R.string.route_progress, path, s.readySessions, s.totalSessions) else path
    }

    fun notificationDetail(c: Context, s: Status): String = when (s.phase) {
        Phase.READY -> c.getString(R.string.notif_ready, latency(c, s.rttMs), s.readySessions, s.totalSessions, s.streams)
        Phase.TUNNELS -> routeProgress(c, s)
        Phase.HANDSHAKE -> routeProgress(c, s) + ". " + detail(c, s)
        else -> detail(c, s)
    }

    fun latency(c: Context, ms: Long): String = when {
        ms < 1 -> c.getString(R.string.rtt_sub_ms)
        ms < 1000 -> c.getString(R.string.rtt_ms, ms)
        else -> c.getString(R.string.rtt_seconds, String.format(ru, "%.1f", ms / 1000.0))
    }

    fun bytes(n: Long): String {
        if (n < 1024) return "$n Б"
        val units = arrayOf("КБ", "МБ", "ГБ", "ТБ")
        var v = n / 1024.0
        var i = 0
        while (v >= 1024 && i < units.lastIndex) { v /= 1024; i++ }
        return String.format(ru, if (v < 10) "%.1f %s" else "%.0f %s", v, units[i])
    }

    fun duration(ms: Long): String {
        val t = ms / 1000
        return String.format(Locale.US, "%d:%02d:%02d", t / 3600, t / 60 % 60, t % 60)
    }
}
