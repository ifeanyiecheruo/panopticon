package com.panopticon.phoneapp.camera

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class EncoderBitrateTest {

    @Test
    fun `the size the flat rate was tuned at keeps it`() {
        assertEquals(4_000_000, EncoderBitrate.forFrames(1792, 1008, 30.0))
    }

    @Test
    fun `fewer pixels, fewer bits`() {
        // The Pixel 7 Pro zoomed to 8.8x encodes 1024x576.
        assertEquals(1_300_000, EncoderBitrate.forFrames(1024, 576, 30.0))
        assertEquals(2_050_000, EncoderBitrate.forFrames(1280, 720, 30.0))
        // Low light halving the frame rate halves the rate, down to the floor.
        assertEquals(2_000_000, EncoderBitrate.forFrames(1792, 1008, 15.0))
        assertEquals(EncoderBitrate.MIN, EncoderBitrate.forFrames(1024, 576, 15.0))
    }

    @Test
    fun `never above the old flat rate, never starved`() {
        assertEquals(EncoderBitrate.MAX, EncoderBitrate.forFrames(3840, 2160, 30.0))
        assertEquals(EncoderBitrate.MIN, EncoderBitrate.forFrames(640, 360, 30.0))
        // A stalled camera is not a rate: clamped to MIN_FPS.
        assertEquals(EncoderBitrate.forFrames(1792, 1008, 5.0), EncoderBitrate.forFrames(1792, 1008, 0.0))
        // Faster than 30 is encoded as 30.
        assertEquals(4_000_000, EncoderBitrate.forFrames(1792, 1008, 60.0))
    }

    @Test
    fun `small wobbles are not worth a change`() {
        assertFalse(EncoderBitrate.worthChanging(1_300_000, 1_250_000))
        assertTrue(EncoderBitrate.worthChanging(1_300_000, 750_000))
        assertTrue(EncoderBitrate.worthChanging(2_000_000, 4_000_000))
    }
}
