package com.panopticon.phoneapp.camera

import android.media.MediaFormat
import android.os.SystemClock
import android.util.Log
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import java.io.File

/**
 * What the live-view routes (`/api/live/start`, `/live/...`) serve from: [CameraGlPipeline]'s
 * [LiveTap], in RECORD and LIVE alike.
 */
interface LiveSource {
    /** Idempotent. The viewer count (1) once broadcasting; 0 if the camera can't broadcast;
     *  [STILL_ARMING] while it is still coming up and the caller should retry. */
    suspend fun startBroadcasting(): Int

    suspend fun stopBroadcasting()

    /** Called on every playlist/segment GET, so the inactivity watchdog knows someone is watching.
     *  [hint] is that viewer's `maxSize` - its display box in pixels, (width, height) - if it
     *  sent one; see [LiveSizing]. */
    fun touch(hint: Pair<Int, Int>? = null)

    /** Why this source won't broadcast right now (`POST /api/live/start` answers `409` with it),
     *  or null if it will. A caller recording can fall back to stills. */
    fun refusal(): String? = null

    fun currentPlaylist(): String?

    fun readSegment(seq: Int): ByteArray?

    /** LL-HLS blocking-reload wait for `(msn, part)` - see [LiveHlsRelay.awaitAtLeast]. */
    fun relayAwaitAtLeast(msn: Int, part: Int?): CompletableDeferred<Unit>?

    /** LL-HLS in-progress part/preload-hint byte range - see [LiveHlsRelay.readInProgressRange]. */
    fun relayReadInProgressRange(seq: Int, startOffset: Int, endOffsetExclusive: Int): ByteArray?

    companion object {
        /** [startBroadcasting] return value: the camera is still coming up; retry shortly. */
        const val STILL_ARMING = -1
    }
}

/**
 * The live view's stream, in RECORD and LIVE alike. While someone is watching, [feed] gets every
 * encoded access unit of the live view's own small encoder ([LiveEncoder], sized by
 * [LiveSizing] from heat and the viewers' [touch] hints - decision 0018); while nobody is, that
 * is one volatile read. On a phone that won't run a second encoder it is fed from the recording
 * encoder instead ([fromRecording]), as before 0018. Switching between RECORD and LIVE doesn't
 * touch it, so a viewer's stream simply carries on.
 *
 * The relay begins on the next keyframe (it drops what comes before), and [requestKeyFrame] asks
 * the encoder for one straight away so a viewer isn't kept waiting for the 1s GOP to come round.
 * An [inactivityTimeoutMs] watchdog stops the relay once no viewer has
 * fetched anything for that long.
 */
internal class LiveTap(
    private val liveDir: File,
    /** Non-null while the phone shouldn't spend on a live view: checked at start and on every
     *  watchdog tick, which ends a broadcast already running. */
    private val refuse: () -> String? = { null },
    /** The encoder has produced its output format, so there is something to broadcast. */
    private val isProducing: () -> Boolean,
    private val requestKeyFrame: () -> Unit,
    private val onBroadcastingChanged: (Boolean) -> Unit,
    private val inactivityTimeoutMs: Long = 15_000L,
) : LiveSource {
    @Volatile private var relay: LiveHlsRelay? = null
    @Volatile private var lastAccessMs = 0L
    private val lock = Any()
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
    private var watchdog: Job? = null
    /** "<w>x<h>" of the stream the relay was started on - see [outputSizeChanged]. */
    @Volatile private var relaySize: String? = null
    @Volatile private var currentSize: String? = null

    /** Viewers' `maxSize` hints, by size, with when each was last asked for. One expires when no
     *  request has carried it for [inactivityTimeoutMs] - its viewer has gone. */
    private val hints = java.util.concurrent.ConcurrentHashMap<Pair<Int, Int>, Long>()

    /** When the current broadcast started (elapsedRealtime), 0 while none. */
    @Volatile var startedAtMs = 0L
        private set

    /** Fed from the recording encoder rather than a [LiveEncoder] of its own - the fallback for
     *  a phone that won't run two. Set by the pipeline. */
    @Volatile var fromRecording = false

    /** The hints still current. */
    fun activeHints(): List<Pair<Int, Int>> {
        val cutoff = SystemClock.elapsedRealtime() - inactivityTimeoutMs
        hints.entries.removeIf { it.value < cutoff }
        return hints.keys.toList()
    }

    val isBroadcasting: Boolean get() = relay != null

    override fun refusal(): String? = refuse()

    override suspend fun startBroadcasting(): Int {
        touch()
        synchronized(lock) {
            if (relay != null) return 1
            if (!isProducing()) return LiveSource.STILL_ARMING
            relay = LiveHlsRelay(liveDir)
            relaySize = currentSize
            startedAtMs = SystemClock.elapsedRealtime()
            watchdog = scope.launch { watch() }
        }
        runCatching(requestKeyFrame).onFailure { Log.w(TAG, "keyframe request failed", it) }
        onBroadcastingChanged(true)
        Log.i(TAG, "live view started" + if (fromRecording) " off the recording encoder ($currentSize)" else "")
        return 1
    }

    override suspend fun stopBroadcasting() = stop("stopped")

    override fun touch(hint: Pair<Int, Int>?) {
        val now = SystemClock.elapsedRealtime()
        lastAccessMs = now
        if (hint != null) hints[hint] = now
    }

    /** Drain thread, once per encoded access unit. Cheap when nobody is watching. */
    fun feed(data: ByteArray, presentationTimeUs: Long, flags: Int, format: MediaFormat) {
        relay?.feed(data, presentationTimeUs, flags, format)
    }

    /**
     * The pipeline is (re)starting its recording encoder at [width] x [height]. That only matters
     * when the stream is the recording's ([fromRecording]): then a new size ends it and the viewer
     * starts over. The live view's own encoder changes size behind a discontinuity instead
     * (see [LiveHlsRelay]).
     */
    fun outputSizeChanged(width: Int, height: Int) {
        val size = "${width}x$height"
        currentSize = size
        if (fromRecording && relay != null && relaySize != size) stop("output size changed to $size")
    }

    /** The pipeline is going away. Doesn't block the caller: the relay's worker can take a
     *  moment to drain, and this runs on whatever thread is tearing the pipeline down. */
    fun close() {
        scope.cancel()
        val r = detach() ?: return
        Thread({ finish(r, "pipeline released") }, "PanopticonLiveTapStop").start()
    }

    private suspend fun watch() {
        while (scope.isActive && relay != null) {
            delay(WATCHDOG_POLL_MS)
            if (SystemClock.elapsedRealtime() - lastAccessMs > inactivityTimeoutMs) {
                stop("no viewer for ${inactivityTimeoutMs}ms")
                return
            }
            refuse()?.let {
                stop(it)
                return
            }
        }
    }

    private fun stop(reason: String) {
        val r = detach() ?: return
        finish(r, reason)
    }

    /** Takes the relay out of service, so [feed] and the routes stop seeing it at once. */
    private fun detach(): LiveHlsRelay? = synchronized(lock) {
        watchdog?.cancel()
        watchdog = null
        hints.clear()
        startedAtMs = 0L
        relay.also { relay = null; relaySize = null }
    }

    private fun finish(r: LiveHlsRelay, reason: String) {
        r.stop()
        onBroadcastingChanged(false)
        Log.i(TAG, "live view ended: $reason")
    }

    override fun currentPlaylist(): String? = relay?.currentPlaylist()

    override fun readSegment(seq: Int): ByteArray? = relay?.readSegment(seq)

    override fun relayAwaitAtLeast(msn: Int, part: Int?): CompletableDeferred<Unit>? = relay?.awaitAtLeast(msn, part)

    override fun relayReadInProgressRange(seq: Int, startOffset: Int, endOffsetExclusive: Int): ByteArray? =
        relay?.readInProgressRange(seq, startOffset, endOffsetExclusive)

    private companion object {
        const val TAG = "LiveTap"
        const val WATCHDOG_POLL_MS = 5_000L
    }
}
