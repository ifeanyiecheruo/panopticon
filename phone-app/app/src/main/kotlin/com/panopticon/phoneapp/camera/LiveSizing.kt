package com.panopticon.phoneapp.camera

import kotlin.math.ceil
import kotlin.math.max
import kotlin.math.min
import kotlin.math.roundToInt

/**
 * The one size the live view is encoded at (docs/design/decisions/0018-live-view-own-encoder.md):
 * the smallest of what heat allows, what the smallest current viewer asked for, and what the
 * recording encoder itself runs at (which already holds no more than the zoom's real pixels).
 *
 * Sizes are compared by their long edge; the live view keeps the recording's aspect ratio and
 * orientation, so one number decides it.
 */
object LiveSizing {
    /** Long edges the live view steps through. A viewer's need is rounded *up* to one of these,
     *  so it is never upscaled on their screen; nothing goes below the smallest. */
    val LADDER = listOf(640, 960, 1280)

    /** The live view's bitrate ceiling - [EncoderBitrate] below that. 1280x720 at 30fps would
     *  otherwise be ~2Mbit/s. */
    const val MAX_BIT_RATE = 1_500_000

    /**
     * The long edge heat allows: 1280 when the phone is cool (or can't say), 960 when `light`,
     * 640 from `moderate`. `severe` shuts the camera down anyway (the thermal guard).
     */
    fun thermalCapLongEdge(severity: Int?): Int = when {
        severity == null || severity <= 0 -> 1280
        severity == 1 -> 960
        else -> 640
    }

    /** `maxSize=<w>x<h>` - a viewer's display box in physical pixels. Null if malformed. */
    fun parseHint(value: String?): Pair<Int, Int>? {
        val m = value?.trim()?.let { Regex("""(\d{1,5})x(\d{1,5})""").matchEntire(it) } ?: return null
        val w = m.groupValues[1].toInt()
        val h = m.groupValues[2].toInt()
        return if (w in 16..16384 && h in 16..16384) w to h else null
    }

    /** The long edge a frame shaped like [encode] needs to fill a viewer's [box] (both width,
     *  height, as displayed - the frame is shown as encoded) without being upscaled. */
    fun neededLongEdge(box: Pair<Int, Int>, encode: Pair<Int, Int>): Int {
        val (bw, bh) = box
        val (w, h) = encode
        return if (w >= h) {
            ceil(min(bw.toDouble(), bh * w.toDouble() / h)).toInt()
        } else {
            ceil(min(bh.toDouble(), bw * h.toDouble() / w)).toInt()
        }
    }

    /**
     * The live long edge: never above [encodeLong] (the recording's) or [capLong] (heat), and
     * the smallest step that still covers the most modest viewer's [needs]. No needs (no viewer
     * said) is the ceiling itself.
     */
    fun chooseLongEdge(encodeLong: Int, capLong: Int, needs: List<Int>): Int {
        val ceiling = min(encodeLong, capLong)
        val need = needs.minOrNull() ?: return ceiling
        val candidates = (LADDER.filter { it < ceiling } + ceiling).sorted()
        return candidates.firstOrNull { it >= need } ?: ceiling
    }

    /** [encode] (width, height, as encoded) scaled to [longEdge] on its longer side: same aspect
     *  and orientation, both edges even. */
    fun sizeAt(encode: Pair<Int, Int>, longEdge: Int): Pair<Int, Int> {
        val (w, h) = encode
        val scale = longEdge.toDouble() / max(w, h)
        fun even(v: Double) = max(2, (v / 2).roundToInt() * 2)
        return even(w * scale) to even(h * scale)
    }

    /** The whole choice: [encode] is the recording encoder's (width, height). */
    fun choose(encode: Pair<Int, Int>, severity: Int?, hints: List<Pair<Int, Int>>): Pair<Int, Int> {
        val long = max(encode.first, encode.second)
        val edge = chooseLongEdge(long, thermalCapLongEdge(severity), hints.map { neededLongEdge(it, encode) })
        return sizeAt(encode, edge)
    }

    /** The next step down from [longEdge], for an encoder that turns a size down; null at the
     *  bottom. */
    fun stepDown(longEdge: Int): Int? = LADDER.filter { it < longEdge }.maxOrNull()
}
