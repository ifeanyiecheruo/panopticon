package com.panopticon.phoneapp.camera

import android.media.MediaCodec
import android.media.MediaCodecInfo
import android.media.MediaFormat
import android.opengl.EGL14
import android.opengl.EGLSurface
import android.os.Bundle
import android.util.Log
import android.view.Surface

/**
 * The live view's own H.264 encoder (docs/design/decisions/0018-live-view-own-encoder.md): the
 * same frame [CameraGlPipeline] draws for the recording, drawn a second time, smaller, into this
 * one's input surface while someone is watching. Its output goes to [onSample] - the live tap -
 * from its own drain thread, so the recording encoder's drain never waits on it.
 *
 * Exists only while there is a viewer. [create] throws if the device won't run it at [width] x
 * [height] (or at all, beside the recording encoder); the pipeline then falls back to tapping
 * the recording encoder.
 */
internal class LiveEncoder private constructor(
    val width: Int,
    val height: Int,
    bitRate: Int,
    private val codec: MediaCodec,
    val inputSurface: Surface,
    private val onSample: (ByteArray, Long, Int, MediaFormat) -> Unit,
) {
    /** On the pipeline's GL thread only: the EGL window surface over [inputSurface]. */
    var eglSurface: EGLSurface = EGL14.EGL_NO_SURFACE

    @Volatile var bitRate: Int = bitRate
        private set

    @Volatile private var running = true
    @Volatile private var format: MediaFormat? = null
    private val drain = Thread(::drainLoop, "PanopticonLiveEncoder").apply { start() }

    fun requestKeyFrame() {
        runCatching { codec.setParameters(Bundle().apply { putInt(MediaCodec.PARAMETER_KEY_REQUEST_SYNC_FRAME, 0) }) }
    }

    fun setBitRate(rate: Int) {
        if (runCatching { codec.setParameters(Bundle().apply { putInt(MediaCodec.PARAMETER_KEY_VIDEO_BITRATE, rate) }) }.isSuccess) {
            bitRate = rate
        }
    }

    /** Stops the drain and frees the codec. The caller destroys [eglSurface] first, on the GL
     *  thread, so nothing draws into a released surface. */
    fun release() {
        running = false
        drain.join(1_000)
        runCatching { codec.signalEndOfInputStream() }
        runCatching { codec.stop() }
        runCatching { codec.release() }
        runCatching { inputSurface.release() }
    }

    private fun drainLoop() {
        val info = MediaCodec.BufferInfo()
        while (running) {
            val idx = try {
                codec.dequeueOutputBuffer(info, DEQUEUE_TIMEOUT_US)
            } catch (e: Exception) {
                if (running) Log.w(TAG, "dequeueOutputBuffer failed: ${e.message}")
                return
            }
            when {
                idx == MediaCodec.INFO_OUTPUT_FORMAT_CHANGED -> format = codec.outputFormat
                idx >= 0 -> {
                    val f = format
                    val isConfig = info.flags and MediaCodec.BUFFER_FLAG_CODEC_CONFIG != 0
                    if (f != null && !isConfig && info.size > 0) {
                        codec.getOutputBuffer(idx)?.let { src ->
                            src.position(info.offset); src.limit(info.offset + info.size)
                            val bytes = ByteArray(info.size).also { src.get(it) }
                            onSample(bytes, info.presentationTimeUs, info.flags, f)
                        }
                    }
                    runCatching { codec.releaseOutputBuffer(idx, false) }
                }
            }
        }
    }

    companion object {
        private const val TAG = "LiveEncoder"
        private const val DEQUEUE_TIMEOUT_US = 10_000L
        private const val I_FRAME_INTERVAL_SEC = 1

        /** A started encoder at [width] x [height], or an exception saying why not. */
        fun create(
            width: Int,
            height: Int,
            bitRate: Int,
            onSample: (ByteArray, Long, Int, MediaFormat) -> Unit,
        ): LiveEncoder {
            val codec = MediaCodec.createEncoderByType(MediaFormat.MIMETYPE_VIDEO_AVC)
            try {
                val caps = codec.codecInfo.getCapabilitiesForType(MediaFormat.MIMETYPE_VIDEO_AVC).videoCapabilities
                require(caps.isSizeSupported(width, height)) { "encoder doesn't take ${width}x$height" }
                val fmt = MediaFormat.createVideoFormat(MediaFormat.MIMETYPE_VIDEO_AVC, width, height).apply {
                    setInteger(MediaFormat.KEY_COLOR_FORMAT, MediaCodecInfo.CodecCapabilities.COLOR_FormatSurface)
                    setInteger(MediaFormat.KEY_BIT_RATE, bitRate)
                    setInteger(MediaFormat.KEY_FRAME_RATE, 30)
                    setInteger(MediaFormat.KEY_I_FRAME_INTERVAL, I_FRAME_INTERVAL_SEC)
                }
                codec.configure(fmt, null, null, MediaCodec.CONFIGURE_FLAG_ENCODE)
                val surface = codec.createInputSurface()
                codec.start()
                return LiveEncoder(width, height, bitRate, codec, surface, onSample)
            } catch (t: Throwable) {
                runCatching { codec.release() }
                throw t
            }
        }
    }
}
