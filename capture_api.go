package kvm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jetkvm/kvm/internal/capture"
	"github.com/pion/webrtc/v4"
)

// captureManager serves on-device screenshots and recordings from the frames
// published by the native video callback (see videoFrames).
var captureManager = capture.NewManager(&videoFrames, nativeVideoSource{}, configuredCaptureMaxDuration)

// defaultRecordingDuration is used when the request names no duration.
const defaultRecordingDuration = 10 * time.Second

// configuredCaptureMaxDuration is the operator-configured recording ceiling.
// The capture package additionally clamps it to capture.HardMaxDuration.
func configuredCaptureMaxDuration() time.Duration {
	if config == nil || config.CaptureMaxDurationSec <= 0 {
		return capture.DefaultMaxDuration
	}
	return time.Duration(config.CaptureMaxDurationSec) * time.Second
}

func rpcGetCaptureMaxDuration() (int, error) {
	return int(captureManager.EffectiveMaxDuration() / time.Second), nil
}

func rpcSetCaptureMaxDuration(seconds int) error {
	max := int(capture.HardMaxDuration / time.Second)
	if seconds < 1 || seconds > max {
		return fmt.Errorf("invalid capture max duration: %d (must be 1-%d seconds)", seconds, max)
	}
	config.CaptureMaxDurationSec = seconds
	if err := SaveConfig(); err != nil {
		return fmt.Errorf("failed to save config: %w", err)
	}
	return nil
}

// nativeVideoSource makes sure the native pipeline is running for a capture.
//
// With a WebRTC session active the pipeline already belongs to that session,
// so it is left alone and its codec is reported. With none, the pipeline is
// started in H.264 and stopped again afterwards, mirroring what the first and
// last session do.
type nativeVideoSource struct{}

func (nativeVideoSource) Acquire(_ context.Context) (capture.Codec, func(), error) {
	videoPauseMu.Lock()
	defer videoPauseMu.Unlock()

	if getActiveSessions() > 0 {
		codec := capture.CodecH264
		if s := currentSession; s != nil && s.codecMimeType == webrtc.MimeTypeH265 {
			codec = capture.CodecH265
		}
		return codec, func() {}, nil
	}

	stopVideoSleepModeTicker()
	if err := setHostDisplayAdvertised(true, "capture", false); err != nil {
		startVideoSleepModeTicker()
		return "", nil, err
	}
	_ = nativeInstance.VideoSetSleepMode(false)
	if err := nativeInstance.VideoSetCodecType(0); err != nil {
		startVideoSleepModeTicker()
		return "", nil, err
	}
	if err := nativeInstance.VideoStart(); err != nil {
		startVideoSleepModeTicker()
		return "", nil, err
	}

	return capture.CodecH264, func() {
		// A session that connected meanwhile now owns the pipeline.
		if getActiveSessions() > 0 {
			return
		}
		stopNativeVideo()
		_ = applyHostDisplayAdvertisement("capture_done")
		startVideoSleepModeTicker()
	}, nil
}

func captureErrorStatus(err error) int {
	switch {
	case errors.Is(err, capture.ErrBusy):
		return http.StatusTooManyRequests
	case errors.Is(err, capture.ErrDurationTooLong), errors.Is(err, capture.ErrInvalidDuration):
		return http.StatusBadRequest
	case errors.Is(err, capture.ErrUnsupportedCodec):
		return http.StatusConflict
	case errors.Is(err, capture.ErrNoKeyframe):
		return http.StatusGatewayTimeout
	default:
		return http.StatusServiceUnavailable
	}
}

func abortCaptureError(c *gin.Context, err error) {
	status := captureErrorStatus(err)
	if status == http.StatusTooManyRequests {
		c.Header("Retry-After", "5")
	}
	sendErrorJsonThenAbort(c, status, err.Error())
}

// handleCaptureScreenshot returns one keyframe (SPS+PPS+IDR) as Annex-B H.264.
func handleCaptureScreenshot(c *gin.Context) {
	frame, err := captureManager.Screenshot(c.Request.Context())
	if err != nil {
		abortCaptureError(c, err)
		return
	}
	c.Header("X-Capture-Format", "h264-annexb")
	c.Data(http.StatusOK, "video/h264", frame)
}

// responseOnFirstWrite lets a handler still return a JSON error if the
// capture fails before any video was written.
type responseOnFirstWrite struct {
	c     *gin.Context
	wrote bool
}

func (w *responseOnFirstWrite) Write(p []byte) (int, error) {
	if !w.wrote {
		w.wrote = true
		w.c.Header("X-Capture-Format", "h264-annexb")
		w.c.Header("Content-Type", "video/h264")
		w.c.Status(http.StatusOK)
	}
	return w.c.Writer.Write(p)
}

// handleCaptureRecording streams an Annex-B H.264 clip. ?duration= is in
// seconds and must not exceed the configured maximum.
func handleCaptureRecording(c *gin.Context) {
	d := defaultRecordingDuration
	if max := captureManager.EffectiveMaxDuration(); d > max {
		d = max
	}
	if v := c.Query("duration"); v != "" {
		parsed, err := capture.ParseDuration(v, captureManager.EffectiveMaxDuration())
		if err != nil {
			abortCaptureError(c, err)
			return
		}
		d = parsed
	}

	// A client that stops reading must not pin the capture slot.
	rc := http.NewResponseController(c.Writer)
	_ = rc.SetWriteDeadline(time.Now().Add(d + 15*time.Second))

	w := &responseOnFirstWrite{c: c}
	if _, err := captureManager.Record(c.Request.Context(), w, d); err != nil {
		if !w.wrote {
			abortCaptureError(c, err)
			return
		}
		// Headers are gone; the truncated stream is all we can signal.
		logger.Warn().Err(err).Msg("capture recording ended early")
	}
}
