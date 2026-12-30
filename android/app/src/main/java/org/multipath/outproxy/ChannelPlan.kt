package org.multipath.outproxy

// Each group owns a stable range of local tunnel ports and a distinct
// aggregation listener. Growing a prefix never moves an established stream.
internal class ChannelPlan(settings: ConnectionSettings) {
    data class Group(val index: Int, val ports: IntRange, val muxPort: Int) {
        val agg = "agg-tunnel-${index + 1}"
        val sam = "sam-${index + 1}"
    }

    private val external = settings.externalRouter
    private val count = if (settings.adaptive) minOf(4, settings.links / 4) else 1
    val width = settings.links / count
    val groups = List(count) { index ->
        val first = settings.basePort + index * width
        Group(index, first until first + width, settings.muxPort + index)
    }
    val upstreams = groups.joinToString(",") { "127.0.0.1:${it.muxPort}" }
    val initialCount = minOf(2, count)

    fun workers(active: Int) = buildList {
        for (group in groups.take(active)) {
            if (external) add(group.sam)
            add(group.agg)
        }
    }
}
