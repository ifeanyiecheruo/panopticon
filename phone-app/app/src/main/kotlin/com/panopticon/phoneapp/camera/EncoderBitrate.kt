package com.panopticon.phoneapp.camera

import kotlin.math.roundToInt

/**
 * The H.264 bitrate for what the encoder is actually fed: its size times the frame rate the
 * camera is really delivering, at a fixed number of bits per pixel.
 *
 * It used to be a flat 4Mbit/s whatever the size. Once the encoder runs below the viewing size
 * ([RecordingSizeSelection.encodeSize]) or the camera slows down in low light, that flat rate
 * spends bits, Wi-Fi airtime for a live viewer, and storage on detail that isn't there.
 *
 * [BITS_PER_PIXEL] is the old flat rate's density at 1792x1008, 30fps, the size it was tuned
 * against, so quality per pixel stays where it was. [MAX] is the old flat rate, so no size gets
 * more than it used to; [MIN] keeps small or slow frames from being starved.
 */
object EncoderBitrate {
    const val BITS_PER_PIXEL = 4_000_000.0 / (1792 * 1008 * 30)
    const val MIN = 750_000
    const val MAX = 4_000_000

    /** Rates are rounded to this, so a frame rate wobbling by a frame doesn't read as a change. */
    private const val STEP = 50_000

    /** Frame rates outside this are clamped: below it is a stall, not a rate to encode for. */
    const val MIN_FPS = 5.0
    const val MAX_FPS = 30.0

    fun forFrames(width: Int, height: Int, fps: Double, max: Int = MAX): Int {
        val f = fps.coerceIn(MIN_FPS, MAX_FPS)
        val raw = width.toDouble() * height * f * BITS_PER_PIXEL
        return ((raw / STEP).roundToInt() * STEP).coerceIn(MIN, max)
    }

    /** Whether [wanted] is far enough from [current] to be worth telling the encoder about. */
    fun worthChanging(current: Int, wanted: Int): Boolean =
        kotlin.math.abs(wanted - current) > current * 0.15
}
