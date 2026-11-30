package com.panopticon.phoneapp.camera

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Test

class LiveSizingTest {

    @Test
    fun `heat lowers the cap a step at a time`() {
        assertEquals(1280, LiveSizing.thermalCapLongEdge(null))
        assertEquals(1280, LiveSizing.thermalCapLongEdge(0))
        assertEquals(960, LiveSizing.thermalCapLongEdge(1))
        assertEquals(640, LiveSizing.thermalCapLongEdge(2))
        assertEquals(640, LiveSizing.thermalCapLongEdge(3))
    }

    @Test
    fun `no viewer preference - the cap, never above the recording`() {
        // 4K recording, cool phone: 1280x720.
        assertEquals(1280 to 720, LiveSizing.choose(2688 to 1512, 0, emptyList()))
        // Warm: 960x540, then 640x360.
        assertEquals(960 to 540, LiveSizing.choose(2688 to 1512, 1, emptyList()))
        assertEquals(640 to 360, LiveSizing.choose(2688 to 1512, 2, emptyList()))
        // A recording already smaller than the cap: its own size.
        assertEquals(1024 to 576, LiveSizing.choose(1024 to 576, 0, emptyList()))
        assertEquals(640 to 360, LiveSizing.choose(640 to 360, 0, emptyList()))
    }

    @Test
    fun `the most modest viewer decides, rounded up so nobody is upscaled`() {
        // A 900x500 player: 16:9 needs 889 across -> 960.
        assertEquals(960 to 540, LiveSizing.choose(2688 to 1512, 0, listOf(900 to 500)))
        // Two viewers: the smaller wins.
        assertEquals(640 to 360, LiveSizing.choose(2688 to 1512, 0, listOf(1920 to 1080, 600 to 340)))
        // A big viewer can't raise it past the cap.
        assertEquals(960 to 540, LiveSizing.choose(2688 to 1512, 1, listOf(3840 to 2160)))
        // A tiny viewer gets the smallest step.
        assertEquals(640 to 360, LiveSizing.choose(2688 to 1512, 0, listOf(200 to 120)))
        // A tall box for a landscape frame: its width decides.
        assertEquals(640 to 360, LiveSizing.choose(2688 to 1512, 0, listOf(400 to 900)))
    }

    @Test
    fun `a rotated recording stays portrait`() {
        assertEquals(720 to 1280, LiveSizing.choose(1512 to 2688, 0, emptyList()))
        assertEquals(540 to 960, LiveSizing.choose(1512 to 2688, 0, listOf(540 to 960)))
    }

    @Test
    fun `hints are parsed strictly`() {
        assertEquals(1280 to 720, LiveSizing.parseHint("1280x720"))
        assertNull(LiveSizing.parseHint("1280"))
        assertNull(LiveSizing.parseHint("0x0"))
        assertNull(LiveSizing.parseHint("big"))
        assertNull(LiveSizing.parseHint(null))
    }

    @Test
    fun `stepping down for an encoder that refuses a size`() {
        assertEquals(960, LiveSizing.stepDown(1280))
        assertEquals(960, LiveSizing.stepDown(1024))
        assertEquals(640, LiveSizing.stepDown(960))
        assertNull(LiveSizing.stepDown(640))
    }
}
