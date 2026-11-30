package com.panopticon.phoneapp.camera

import org.junit.Assert.assertEquals
import org.junit.Test

class EncodeSizeTest {

    // The Pixel 7 Pro telephoto's offered sizes (GET /api/camera/capabilities, 2026-11-29).
    private val pixel7Pro = listOf(
        3840 to 2160, 3264 to 1836, 2688 to 1512, 1920 to 1080,
        1792 to 1008, 1280 to 720, 1024 to 576, 640 to 360,
    )

    private fun pick(viewing: Pair<Int, Int>, glResidual: Float, offered: List<Pair<Int, Int>> = pixel7Pro): Pair<Int, Int> {
        val i = RecordingSizeSelection.encodeIndex(viewing, glResidual, offered)
        return if (i < 0) viewing else offered[i]
    }

    @Test
    fun `the whole zoom in the camera keeps the viewing size`() {
        assertEquals(1792 to 1008, pick(1792 to 1008, 1f))
        assertEquals(3840 to 2160, pick(3840 to 2160, 1.0005f))
    }

    @Test
    fun `GL's part of the zoom caps the encoder at the real pixels the view holds`() {
        // 8.76x on the Pixel 7 Pro: 5.13x in the camera, 1.71x GL - ~1048x590 real pixels.
        assertEquals(1024 to 576, pick(1792 to 1008, 1.7094185f))
        // Just under the slack, the next size up.
        assertEquals(1280 to 720, pick(1792 to 1008, 1.6f))
        // 4K with 2x of GL: 1920x1080 real.
        assertEquals(1920 to 1080, pick(3840 to 2160, 2f))
        // Far into GL zoom: the smallest offered size that still covers it.
        assertEquals(640 to 360, pick(1792 to 1008, 2.9f))
        // Further than the smallest size covers: that size, never one too small for the view.
        assertEquals(640 to 360, pick(1792 to 1008, 6f))
    }

    @Test
    fun `never another aspect ratio, nor bigger than the viewing size`() {
        val offered = listOf(1280 to 960, 1600 to 1200, 2560 to 1440, 1920 to 1080)
        // 4:3 sizes are skipped, and nothing above 1920x1080 is chosen.
        assertEquals(1920 to 1080, pick(1920 to 1080, 1.1f, offered))
        // Nothing smaller at 16:9 fits: the viewing size.
        assertEquals(1920 to 1080, pick(1920 to 1080, 1.5f, offered))
    }
}
