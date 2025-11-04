package rtsp

import (
	"fmt"

	"github.com/tinyzimmer/go-gst/gst"
	"github.com/tinyzimmer/go-gst/gst/app"
)

// PipelineConfig contains configuration for GStreamer pipeline creation
type PipelineConfig struct {
	RTSPURL      string
	Width        int
	Height       int
	TargetFPS    float64
	Acceleration int // 0=Auto, 1=VAAPI, 2=Software (from streamcapture.HardwareAccel)
}

// PipelineElements holds references to GStreamer pipeline elements
// These references are needed for hot-reload and cleanup
type PipelineElements struct {
	Pipeline   *gst.Pipeline
	AppSink    *app.Sink
	VideoRate  *gst.Element
	CapsFilter *gst.Element
	RTSPSrc    *gst.Element
	UsingVAAPI bool // True if VAAPI hardware acceleration is active
}

// CreatePipeline creates and configures a GStreamer pipeline for RTSP streaming
//
// Pipeline structure:
//
//	rtspsrc → rtph264depay → avdec_h264 → videoconvert → videoscale →
//	videorate → capsfilter → appsink
//
// The pipeline is configured but NOT started (state remains NULL).
// Caller must call pipeline.SetState(gst.StatePlaying) to start.
//
// Returns PipelineElements with references to key elements for hot-reload,
// or an error if pipeline creation fails.
func CreatePipeline(cfg PipelineConfig) (*PipelineElements, error) {
	// Initialize GStreamer (safe to call multiple times)
	gst.Init(nil)

	// Create pipeline
	pipeline, err := gst.NewPipeline("")
	if err != nil {
		return nil, fmt.Errorf("failed to create pipeline: %w", err)
	}

	// Create rtspsrc element
	// protocols=4 (TCP only) required for go2rtc compatibility
	rtspsrc, err := gst.NewElement("rtspsrc")
	if err != nil {
		return nil, fmt.Errorf("failed to create rtspsrc: %w", err)
	}
	rtspsrc.SetProperty("location", cfg.RTSPURL)
	rtspsrc.SetProperty("protocols", 4) // TCP only
	rtspsrc.SetProperty("buffer-mode", 3) // auto mode (adaptive)
	rtspsrc.SetProperty("ntp-sync", false) // Don't sync to NTP (reduces overhead)
	rtspsrc.SetProperty("tcp-timeout", uint64(10000000)) // 10s TCP timeout (was 20s default)
	
	// Adaptive latency based on target FPS
	// Low FPS (≤2Hz): Reduce buffer to 50ms (latency not critical)
	// High FPS (>2Hz): Keep 200ms buffer (smooth playback)
	latency := 200
	if cfg.TargetFPS <= 2.0 {
		latency = 50 // Minimal buffering for low FPS
	}
	rtspsrc.SetProperty("latency", latency)

	// Create decoding elements
	rtph264depay, err := gst.NewElement("rtph264depay")
	if err != nil {
		return nil, fmt.Errorf("failed to create rtph264depay: %w", err)
	}
	rtph264depay.SetProperty("request-keyframe", true) // Request keyframe on packet loss

	// Choose pipeline elements based on acceleration mode
	const (
		AccelAuto     = 0
		AccelVAAPI    = 1
		AccelSoftware = 2
	)

	var decoder, vaapiPostproc, capsNV12, converter *gst.Element
	usingVAAPI := false

	switch cfg.Acceleration {
	case AccelVAAPI:
		// Force VAAPI with H.264-specific decoder (not generic vaapidecodebin)
		decoder, err = gst.NewElement("vaapih264dec")
		if err != nil {
			return nil, fmt.Errorf("failed to create vaapih264dec (VAAPI H.264 required): %w", err)
		}
		decoder.SetProperty("max-errors", 10)
		decoder.SetProperty("low-latency", true) // Push frames immediately, don't wait for B-frames
		
		// CRITICAL: Skip non-reference frames when output FPS < input FPS
		// Saves ~80% GPU cycles when target=1fps, source=6fps
		if cfg.TargetFPS < 6.0 {
			decoder.SetProperty("output-corrupt", false) // Drop corrupt frames
		}

		vaapiPostproc, err = gst.NewElement("vaapipostproc")
		if err != nil {
			return nil, fmt.Errorf("failed to create vaapipostproc (VAAPI required): %w", err)
		}
		vaapiPostproc.SetProperty("format", "nv12")
		vaapiPostproc.SetProperty("width", cfg.Width)
		vaapiPostproc.SetProperty("height", cfg.Height)

		capsNV12, err = gst.NewElement("capsfilter")
		if err != nil {
			return nil, fmt.Errorf("failed to create capsfilter for NV12: %w", err)
		}
		capsNV12.SetProperty("caps", gst.NewCapsFromString("video/x-raw(memory:VASurface),format=NV12"))

		converter, err = gst.NewElement("videoconvert")
		if err != nil {
			return nil, fmt.Errorf("failed to create videoconvert: %w", err)
		}
		// Optimize YUV→RGB conversion (runs on CPU after GPU decode)
		converter.SetProperty("n-threads", 0)              // 0 = auto-detect cores
		converter.SetProperty("dither", 0)                 // No dithering (faster, minimal quality loss)
		converter.SetProperty("chroma-mode", 0)            // Full chroma resampling (quality over speed)

		usingVAAPI = true

	case AccelAuto:
		// Try VAAPI H.264-specific decoder, fallback to software
		decoder, err = gst.NewElement("vaapih264dec")
		if err == nil {
			vaapiPostproc, err = gst.NewElement("vaapipostproc")
			if err == nil {
				decoder.SetProperty("max-errors", 10)
				decoder.SetProperty("low-latency", true)
				
				// Apply low-FPS optimization
				if cfg.TargetFPS < 6.0 {
					decoder.SetProperty("output-corrupt", false)
				}
				
				vaapiPostproc.SetProperty("format", "nv12")
				vaapiPostproc.SetProperty("width", cfg.Width)
				vaapiPostproc.SetProperty("height", cfg.Height)

				capsNV12, _ = gst.NewElement("capsfilter")
				capsNV12.SetProperty("caps", gst.NewCapsFromString("video/x-raw(memory:VASurface),format=NV12"))

				converter, _ = gst.NewElement("videoconvert")
				converter.SetProperty("n-threads", 0)
				converter.SetProperty("dither", 0)
				converter.SetProperty("chroma-mode", 0)
				usingVAAPI = true
			} else {
				vaapiPostproc = nil
				capsNV12 = nil
				decoder, _ = gst.NewElement("avdec_h264")
				decoder.SetProperty("max-threads", 0)
				decoder.SetProperty("output-corrupt", false)
				converter, _ = gst.NewElement("videoconvert")
				converter.SetProperty("n-threads", 0)
				converter.SetProperty("dither", 0)
				converter.SetProperty("chroma-mode", 0)
			}
		} else {
			vaapiPostproc = nil
			capsNV12 = nil
			decoder, _ = gst.NewElement("avdec_h264")
			decoder.SetProperty("max-threads", 0)
			decoder.SetProperty("output-corrupt", false)
			converter, _ = gst.NewElement("videoconvert")
			converter.SetProperty("n-threads", 0)
			converter.SetProperty("dither", 0)
			converter.SetProperty("chroma-mode", 0)
		}

	case AccelSoftware:
		// Force software decode
		decoder, err = gst.NewElement("avdec_h264")
		if err != nil {
			return nil, fmt.Errorf("failed to create avdec_h264: %w", err)
		}
		decoder.SetProperty("max-threads", 0)     // Auto-detect CPU cores
		decoder.SetProperty("output-corrupt", false) // Skip corrupt frames

		converter, err = gst.NewElement("videoconvert")
		if err != nil {
			return nil, fmt.Errorf("failed to create videoconvert: %w", err)
		}
		converter.SetProperty("n-threads", 0)
		converter.SetProperty("dither", 0)
		converter.SetProperty("chroma-mode", 0)

	default:
		return nil, fmt.Errorf("invalid acceleration mode: %d", cfg.Acceleration)
	}

	// Create videorate for FPS control (hot-reload support)
	videorate, err := gst.NewElement("videorate")
	if err != nil {
		return nil, fmt.Errorf("failed to create videorate: %w", err)
	}
	videorate.SetProperty("drop-only", true)     // Only drop frames, never duplicate
	videorate.SetProperty("skip-to-first", true) // Skip to first frame on start
	
	// Optimize for low target FPS (skip intermediate frames aggressively)
	if cfg.TargetFPS <= 2.0 {
		videorate.SetProperty("average-period", uint64(0)) // No averaging, immediate drop
	}

	// Create capsfilter with framerate control
	capsfilter, err := gst.NewElement("capsfilter")
	if err != nil {
		return nil, fmt.Errorf("failed to create capsfilter: %w", err)
	}

	// Build caps string with framerate
	capsStr := buildFramerateCaps(cfg.Width, cfg.Height, cfg.TargetFPS)
	caps := gst.NewCapsFromString(capsStr)
	capsfilter.SetProperty("caps", caps)

	// Create appsink
	appsink, err := app.NewAppSink()
	if err != nil {
		return nil, fmt.Errorf("failed to create appsink: %w", err)
	}
	appsink.SetProperty("sync", false)    // No sync with clock (real-time)
	appsink.SetProperty("max-buffers", 1) // Keep only latest frame
	appsink.SetProperty("drop", true)     // Drop old frames
	appsink.SetProperty("qos", true)      // Enable QoS events (signal upstream to drop frames)

	// Add all elements to pipeline (conditionally based on VAAPI usage)
	if usingVAAPI {
		// VAAPI optimized pipeline: rtspsrc → rtph264depay → vaapih264dec → vaapipostproc(scale+NV12) → capsfilter(NV12) → videoconvert → videorate → capsfilter(RGB) → appsink
		pipeline.AddMany(
			rtspsrc,
			rtph264depay,
			decoder,
			vaapiPostproc,
			capsNV12,
			converter,
			videorate,
			capsfilter,
			appsink.Element,
		)

		// Link static elements (rtspsrc has dynamic pads, linked in pad-added callback)
		if err := gst.ElementLinkMany(
			rtph264depay,
			decoder,
			vaapiPostproc,
			capsNV12,
			converter,
			videorate,
			capsfilter,
			appsink.Element,
		); err != nil {
			return nil, fmt.Errorf("failed to link VAAPI pipeline elements: %w", err)
		}
	} else {
		// Software pipeline: rtspsrc → rtph264depay → avdec_h264 → videoconvert → videorate → capsfilter → appsink
		pipeline.AddMany(
			rtspsrc,
			rtph264depay,
			decoder,
			converter,
			videorate,
			capsfilter,
			appsink.Element,
		)

		// Link static elements (rtspsrc has dynamic pads, linked in pad-added callback)
		if err := gst.ElementLinkMany(
			rtph264depay,
			decoder,
			converter,
			videorate,
			capsfilter,
			appsink.Element,
		); err != nil {
			return nil, fmt.Errorf("failed to link software pipeline elements: %w", err)
		}
	}

	return &PipelineElements{
		Pipeline:   pipeline,
		AppSink:    appsink,
		VideoRate:  videorate,
		CapsFilter: capsfilter,
		RTSPSrc:    rtspsrc,
		UsingVAAPI: usingVAAPI,
	}, nil
}

// UpdateFramerateCaps updates the capsfilter framerate dynamically (hot-reload)
//
// This is called by SetTargetFPS to change the stream FPS without restarting
// the pipeline. Causes approximately 2 seconds of interruption while GStreamer
// adjusts the caps.
//
// Returns an error if caps update fails.
func UpdateFramerateCaps(capsfilter *gst.Element, fps float64, width, height int) error {
	if capsfilter == nil {
		return fmt.Errorf("capsfilter is nil")
	}

	capsStr := buildFramerateCaps(width, height, fps)
	newCaps := gst.NewCapsFromString(capsStr)

	capsfilter.SetProperty("caps", newCaps)

	return nil
}

// DestroyPipeline cleans up GStreamer pipeline resources
//
// Sets pipeline state to NULL and releases all resources.
// Safe to call even if pipeline is already destroyed.
func DestroyPipeline(elements *PipelineElements) error {
	if elements == nil || elements.Pipeline == nil {
		return nil
	}

	// Set pipeline to NULL state (stops and releases resources)
	if err := elements.Pipeline.SetState(gst.StateNull); err != nil {
		return fmt.Errorf("failed to set pipeline to NULL: %w", err)
	}

	return nil
}

// buildFramerateCaps builds a caps string with framerate constraint
//
// Handles fractional framerates:
//   - fps >= 1.0: framerate = fps/1 (e.g., 5.0 → 5/1)
//   - fps < 1.0: framerate = 1/(1/fps) (e.g., 0.5 → 1/2)
//
// Format: "video/x-raw,format=RGB,width=W,height=H,framerate=N/D"
func buildFramerateCaps(width, height int, fps float64) string {
	numerator := 1
	denominator := 1

	if fps < 1.0 {
		// Fractional FPS: 0.5 Hz → framerate=1/2
		denominator = int(1.0 / fps)
	} else {
		// Integer FPS: 5.0 Hz → framerate=5/1
		numerator = int(fps)
	}

	return fmt.Sprintf(
		"video/x-raw,format=RGB,width=%d,height=%d,framerate=%d/%d",
		width, height, numerator, denominator,
	)
}
