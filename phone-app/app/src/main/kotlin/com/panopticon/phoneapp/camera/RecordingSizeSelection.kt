package com.panopticon.phoneapp.camera

import android.graphics.SurfaceTexture
import android.hardware.camera2.CameraCharacteristics
import android.hardware.camera2.CameraManager
import android.media.MediaCodecList
import android.media.MediaFormat
import android.util.Size

/**
 * Shared recording-size selection so RECORD and LIVE (both [CameraGlPipeline]) and calibration pick
 * the exact same size for the same requested `videoResolution` - both now capture through a
 * `SurfaceTexture` (see [CameraFraming]/[GlBlit]), so there's a single, shared enumeration and
 * fallback ladder rather than two pipelines guessing independently and risking divergent aspect
 * ratios (which used to show up as a live-preview/recording viewport mismatch, worse the more the
 * user had zoomed in).
 */
internal object RecordingSizeSelection {

    /** Exact match on [want] if present, else 720p, else the largest size at or below 720p,
     *  else a hardcoded 1280x720. Shared fallback ladder for both pipelines. */
    fun select(supported: List<Size>, want: Size?): Size {
        want?.let { w -> supported.firstOrNull { it.width == w.width && it.height == w.height }?.let { return it } }
        return supported.firstOrNull { it.width == 1280 && it.height == 720 }
            ?: supported.filter { it.width <= 1280 && it.height <= 720 }.maxByOrNull { it.width.toLong() * it.height }
            ?: Size(1280, 720)
    }

    /**
     * The size RECORD mode ([CameraGlPipeline]) captures and encodes at for [id]: the viewing size
     * named by [videoResolution], exactly as LIVE does - never reduced for zoom.
     *
     * It used to be reduced (to 1024x576 at 4.2x on a Pixel 6) on the reasoning that digital zoom
     * is a crop-and-upscale, so a zoomed view only holds `viewing x fraction` real pixels. That
     * stopped being true when zoom moved into the camera: most of it is now `CONTROL_ZOOM_RATIO`,
     * which the ISP crops from the full sensor and reads out at the *stream* size, so a smaller
     * stream threw away real detail before GL's residual crop magnified what was left. At 2.7x
     * hardware + 1.6x GL that left ~640 real pixels across a recording against ~2400 in the live
     * preview (2026-09-29) - visibly soft clips beside a sharp preview. The bitrate follows the
     * encode size ([EncoderBitrate]), never the stream size, so the stream costs camera work only.
     *
     * Falls back to 1280x720 when the camera/codec can't be queried.
     */
    fun recordingSize(cameraManager: CameraManager, id: String, videoResolution: String): Size =
        recordModeSize(cameraManager, id, videoResolution) ?: Size(1280, 720)

    /** The size RECORD mode ([CameraGlPipeline]) would pick for [id] given [videoResolution],
     *  used by LIVE to keep its own aspect ratio in step. `null` if the camera/codec can't be
     *  queried (caller should fall back to its own independent selection). */
    fun recordModeSize(cameraManager: CameraManager, id: String, videoResolution: String): Size? =
        runCatching { select(supportedSizes(cameraManager, id), parseVideoSize(videoResolution)) }.getOrNull()

    /**
     * How far below the real detail the encoded size may fall: the nearest offered size is rarely
     * an exact fit, and a few percent short is not visible. At 8.8x on the Pixel 7 Pro (1.71x of
     * it GL) the view holds ~1048x590 real pixels, and this takes 1024x576 rather than 1280x720.
     */
    const val ENCODE_SLACK = 0.05

    /**
     * The size to **encode** at, given the [viewing] size the camera streams at and the part of
     * the zoom GL makes up by magnifying ([ZoomGeometry.Split.glResidual]) - the smallest of
     * [offered] (at [viewing]'s aspect ratio, no bigger than it) that still holds every real pixel
     * the view has, within [ENCODE_SLACK]. [viewing] when GL magnifies nothing or nothing smaller
     * fits.
     *
     * Only GL's part of the zoom is counted. The camera's part is a crop the ISP reads out at the
     * full stream size, so it costs no detail - counting it is what made recordings soft once
     * before (see [recordingSize]). GL's part is a plain upscale of `viewing / glResidual` stream
     * pixels, so encoding above that spends encoder work, and heat, on interpolated pixels.
     *
     * Only the encoder shrinks: the camera still streams at [viewing], and the zoom calibration
     * and aspect trim stay keyed to it.
     */
    fun encodeSize(viewing: Size, glResidual: Float, offered: List<Size>): Size {
        val i = encodeIndex(viewing.width to viewing.height, glResidual, offered.map { it.width to it.height })
        return if (i < 0) viewing else offered[i]
    }

    /** [encodeSize] on plain width/height pairs: the index into [offered] to encode at, or -1 for
     *  [viewing] itself. */
    fun encodeIndex(viewing: Pair<Int, Int>, glResidual: Float, offered: List<Pair<Int, Int>>): Int {
        if (!(glResidual > 1.001f)) return -1
        val (vw, vh) = viewing
        val needW = vw / glResidual * (1 - ENCODE_SLACK)
        val needH = vh / glResidual * (1 - ENCODE_SLACK)
        val aspect = vw.toDouble() / vh
        return offered.indices
            .filter { val (w, h) = offered[it]; kotlin.math.abs(w.toDouble() / h - aspect) < aspect * 0.01 }
            .filter { val (w, h) = offered[it]; w <= vw && h <= vh && w >= needW && h >= needH }
            .minByOrNull { val (w, h) = offered[it]; w.toLong() * h }
            ?: -1
    }

    /** The sizes [id] can both stream and encode at - what [encodeSize] chooses among. Empty when
     *  the camera or codec can't be queried. Not cheap (it enumerates the codecs): read once. */
    fun offeredSizes(cameraManager: CameraManager, id: String): List<Size> =
        runCatching { supportedSizes(cameraManager, id) }.getOrDefault(emptyList())

    private fun supportedSizes(cameraManager: CameraManager, id: String): List<Size> {
        // Callers hand this either a plain camera id or a "<logical>:<physical>" target, and
        // getCameraCharacteristics throws on the composite form. The pipeline happened to pass
        // the resolved half and the HTTP route the composite, so the same selection silently
        // disagreed between what was recorded and what the API reported it as.
        val (logicalId, physId) = CameraCapabilitiesReader.splitTarget(id)
        val chars = runCatching { cameraManager.getCameraCharacteristics(physId ?: logicalId) }
            .getOrElse { cameraManager.getCameraCharacteristics(logicalId) }
        val map = chars.get(CameraCharacteristics.SCALER_STREAM_CONFIGURATION_MAP)
        val camSizes = map?.getOutputSizes(SurfaceTexture::class.java)?.toList() ?: emptyList()
        val caps = avcVideoCapabilities()
        return camSizes.filter { caps == null || caps.isSizeSupported(it.width, it.height) }
    }

    private fun avcVideoCapabilities() = MediaCodecList(MediaCodecList.REGULAR_CODECS).codecInfos
        .firstOrNull { it.isEncoder && it.supportedTypes.any { t -> t.equals(MediaFormat.MIMETYPE_VIDEO_AVC, true) } }
        ?.getCapabilitiesForType(MediaFormat.MIMETYPE_VIDEO_AVC)?.videoCapabilities
}

/** "1920x1080" -> Size(1920, 1080); anything unparseable -> null. */
internal fun parseVideoSize(s: String): Size? {
    val parts = s.split('x', 'X')
    if (parts.size != 2) return null
    val w = parts[0].trim().toIntOrNull() ?: return null
    val h = parts[1].trim().toIntOrNull() ?: return null
    return if (w > 0 && h > 0) Size(w, h) else null
}
