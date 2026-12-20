package handlers

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// HWAccelKind identifies a hardware-accelerated H.264 encode backend.
type HWAccelKind string

const (
	HWNone         HWAccelKind = "none"
	HWNVENC        HWAccelKind = "nvenc"
	HWQSV          HWAccelKind = "qsv"
	HWVAAPI        HWAccelKind = "vaapi"
	HWVideoToolbox HWAccelKind = "videotoolbox"
)

// vaapiDefaultDevice is the render node used for VAAPI and Linux QSV.
// In Docker this requires `--device /dev/dri` (or equivalent) to be passed
// through; if the node is absent we fall back to CPU.
const vaapiDefaultDevice = "/dev/dri/renderD128"

// HWAccelCaps describes the hardware capabilities detected for a given ffmpeg
// binary plus the configured preference. It is computed once (the probe runs a
// real null test-encode) and reused for every transcode.
type HWAccelCaps struct {
	// Encode is the chosen H.264 encode backend (HWNone => CPU libx264).
	Encode HWAccelKind
	// EncodeDevice is the Linux render node for VAAPI/QSV (empty on Windows QSV).
	EncodeDevice string
	// Tonemap is the verified HDR/DV -> SDR tone-mapping implementation:
	//   "libplacebo" — GPU (Vulkan); the only path that correctly applies the
	//                  Dolby Vision RPU (incl. Profile 5), preferred when usable.
	//   "opencl"     — GPU (tonemap_opencl), vendor-neutral, HDR10/HLG only.
	//   "zscale"     — CPU (libzimg), reliable fallback, HDR10/HLG only.
	//   ""           — no tone mapping available (naive transcode).
	Tonemap string
	// Zscale reports whether the CPU tone-map fallback is compiled in.
	Zscale bool
}

type HWAccelStatus struct {
	Configured       string `json:"configured"`
	EffectiveEncoder string `json:"effectiveEncoder"`
	HardwareEncode   bool   `json:"hardwareEncode"`
	ToneMapper       string `json:"toneMapper,omitempty"`
	RetryAfter       string `json:"retryAfter,omitempty"`
}

// videoEncodePlan is the concrete set of ffmpeg arguments for one transcode,
// derived from HWAccelCaps plus whether tone mapping is required.
type videoEncodePlan struct {
	// GlobalArgs are options that must precede -i (device initialization).
	GlobalArgs []string
	// Filter is the -vf value ("" when no filtering is needed).
	Filter string
	// EncoderArgs are the output-side codec options (-c:v ...).
	EncoderArgs []string
	// Tonemapped reports whether the output was tone mapped to SDR. When true
	// the HLS playlist must advertise SDR rather than PQ.
	Tonemapped bool
	// HardwareEncode reports whether a GPU encoder was selected.
	HardwareEncode bool
	// Kind is the encode backend used (for logging).
	Kind HWAccelKind
	// Tonemap is the selected tone-mapping implementation, if any.
	Tonemap string
	// Upload is the end of Filter that hands the frames to a hardware encoder
	// (VAAPI, QSV), "" for encoders taking frames from system memory.
	Upload string
}

const hwAccelFailureRetryDelay = 5 * time.Minute

// videoTranscodingDisabled reports the server-wide "Disable Video Transcoding"
// setting (Transmux): video is copied for every client, never re-encoded.
func (m *HLSManager) videoTranscodingDisabled() bool {
	if m == nil || m.configManager == nil {
		return false
	}
	settings, err := m.configManager.Load()
	return err == nil && settings.Transmux.DisableVideoTranscoding
}

// audioTranscodingDisabled reports the server-wide "Disable Audio Transcoding"
// setting (Transmux): audio is copied for every client, never converted.
func (m *HLSManager) audioTranscodingDisabled() bool {
	if m == nil || m.configManager == nil {
		return false
	}
	settings, err := m.configManager.Load()
	return err == nil && settings.Transmux.DisableAudioTranscoding
}

// hwAccelCaps lazily detects hardware support and caches it by configured
// preference. Changing the setting therefore takes effect on the next web
// transcode without restarting the server.
func (m *HLSManager) hwAccelCaps() HWAccelCaps {
	pref := "auto"
	if m.configManager != nil {
		if settings, err := m.configManager.Load(); err == nil {
			if p := strings.ToLower(strings.TrimSpace(settings.Transmux.HardwareAcceleration)); p != "" {
				pref = p
			}
		} else {
			log.Printf("[hwaccel] failed to load configured preference; using %q: %v", pref, err)
		}
	}

	m.hwAccelMu.Lock()
	defer m.hwAccelMu.Unlock()
	if m.hwAccelReady && m.hwAccelPref == pref &&
		(m.hwAccelRetryAfter.IsZero() || time.Now().Before(m.hwAccelRetryAfter)) {
		log.Printf("[hwaccel] using cached capabilities: preference=%s encoder=%s device=%q tonemap=%s retryAfter=%s",
			pref, effectiveEncoderName(m.hwAccel), m.hwAccel.EncodeDevice, effectiveTonemapName(m.hwAccel),
			formatHWAccelRetryTime(m.hwAccelRetryAfter))
		return m.hwAccel
	}

	log.Printf("[hwaccel] detecting capabilities: preference=%s ffmpeg=%q previousPreference=%q ready=%v retryAfter=%s",
		pref, m.ffmpegPath, m.hwAccelPref, m.hwAccelReady, formatHWAccelRetryTime(m.hwAccelRetryAfter))
	m.hwAccel = detectHWAccel(m.ffmpegPath, pref)
	m.hwAccelPref = pref
	m.hwAccelReady = true
	m.hwAccelRetryAfter = time.Time{}
	log.Printf("[hwaccel] detection complete: preference=%s encoder=%s hardwareEncode=%v device=%q tonemap=%s zscale=%v",
		pref, effectiveEncoderName(m.hwAccel), m.hwAccel.Encode != HWNone, m.hwAccel.EncodeDevice,
		effectiveTonemapName(m.hwAccel), m.hwAccel.Zscale)
	return m.hwAccel
}

// markHWAccelFailed moves subsequent sessions to software encoding after a
// real media graph fails on the selected hardware path. Auto detection is
// retried later in case the failure was a transient driver/session-limit issue.
func (m *HLSManager) markHWAccelFailed(kind HWAccelKind) {
	if kind == HWNone {
		return
	}
	m.hwAccelMu.Lock()
	defer m.hwAccelMu.Unlock()
	if !m.hwAccelReady || m.hwAccel.Encode != kind {
		log.Printf("[hwaccel] ignoring failure quarantine for encoder=%s because cached encoder=%s ready=%v",
			kind, m.hwAccel.Encode, m.hwAccelReady)
		return
	}
	log.Printf("[hwaccel] quarantining failed encoder=%s for %s; subsequent web transcodes will use software encoding",
		kind, hwAccelFailureRetryDelay)
	m.hwAccel = detectHWAccel(m.ffmpegPath, string(HWNone))
	m.hwAccelPref = currentHWAccelPreference(m.configManager)
	m.hwAccelReady = true
	m.hwAccelRetryAfter = time.Now().Add(hwAccelFailureRetryDelay)
	log.Printf("[hwaccel] software fallback active: configuredPreference=%s encoder=%s tonemap=%s retryAfter=%s",
		m.hwAccelPref, effectiveEncoderName(m.hwAccel), effectiveTonemapName(m.hwAccel),
		formatHWAccelRetryTime(m.hwAccelRetryAfter))
}

func currentHWAccelPreference(provider ConfigProvider) string {
	pref := "auto"
	if provider == nil {
		return pref
	}
	settings, err := provider.Load()
	if err != nil {
		return pref
	}
	if value := strings.ToLower(strings.TrimSpace(settings.Transmux.HardwareAcceleration)); value != "" {
		return value
	}
	return pref
}

func (m *HLSManager) HardwareAccelerationStatus() HWAccelStatus {
	caps := m.hwAccelCaps()
	status := HWAccelStatus{
		Configured:       currentHWAccelPreference(m.configManager),
		EffectiveEncoder: string(caps.Encode),
		HardwareEncode:   caps.Encode != HWNone,
		ToneMapper:       caps.Tonemap,
	}
	if caps.Encode == HWNone {
		status.EffectiveEncoder = "libx264"
	}
	m.hwAccelMu.Lock()
	if !m.hwAccelRetryAfter.IsZero() && time.Now().Before(m.hwAccelRetryAfter) {
		status.RetryAfter = m.hwAccelRetryAfter.UTC().Format(time.RFC3339)
	}
	m.hwAccelMu.Unlock()
	log.Printf("[hwaccel] status: configured=%s effectiveEncoder=%s hardwareEncode=%v toneMapper=%s retryAfter=%s",
		status.Configured, status.EffectiveEncoder, status.HardwareEncode,
		status.ToneMapper, status.RetryAfter)
	return status
}

func effectiveEncoderName(caps HWAccelCaps) string {
	if caps.Encode == HWNone {
		return "libx264"
	}
	return string(caps.Encode)
}

func effectiveTonemapName(caps HWAccelCaps) string {
	if caps.Tonemap == "" {
		return "none"
	}
	return caps.Tonemap
}

func formatHWAccelRetryTime(retryAfter time.Time) string {
	if retryAfter.IsZero() {
		return "none"
	}
	return retryAfter.UTC().Format(time.RFC3339)
}

func shouldFallbackHardwareEncode(commandErr, contextErr error, idleTriggered, inputErrored bool, plan videoEncodePlan, actualSegments int, attempted bool) bool {
	return commandErr != nil &&
		contextErr == nil &&
		!idleTriggered &&
		!inputErrored &&
		plan.HardwareEncode &&
		actualSegments == 0 &&
		!attempted
}

// detectHWAccel probes the ffmpeg binary and host devices to pick the best
// working H.264 encode backend honoring the configured preference. "auto"
// tries each candidate in priority order and verifies it with a tiny null
// test-encode; the first that succeeds wins. Any explicit preference that
// fails verification falls back to CPU.
func detectHWAccel(ffmpegPath, pref string) HWAccelCaps {
	caps := HWAccelCaps{Encode: HWNone}
	if strings.TrimSpace(ffmpegPath) == "" {
		log.Printf("[hwaccel] detection stopped: FFmpeg path is empty; using libx264 with no verified tone mapper")
		return caps
	}

	encoders := ffmpegEncoderSet(ffmpegPath)
	filters := ffmpegFilterSet(ffmpegPath)
	caps.Zscale = filters["zscale"]
	log.Printf("[hwaccel] FFmpeg capabilities: h264_nvenc=%v h264_qsv=%v h264_vaapi=%v h264_videotoolbox=%v libplacebo=%v tonemap_opencl=%v zscale=%v",
		encoders["h264_nvenc"], encoders["h264_qsv"], encoders["h264_vaapi"],
		encoders["h264_videotoolbox"], filters["libplacebo"], filters["tonemap_opencl"], filters["zscale"])

	pref = strings.ToLower(strings.TrimSpace(pref))
	if pref == "" {
		pref = "auto"
	}
	log.Printf("[hwaccel] normalized hardware acceleration preference=%s", pref)

	// Pick the best tone-mapping implementation that actually works. GPU paths
	// require a runtime device (Vulkan/OpenCL) that may be absent even when the
	// filter is compiled in — so each is verified with a null filter-graph run.
	// libplacebo is preferred: it is the only filter that applies the Dolby
	// Vision RPU correctly (other paths mishandle DV Profile 5's IPT base layer).
	// An explicit "none" preference disables GPU tone mapping as well as GPU
	// encoding. CPU zscale remains available for HDR10/DV7/DV8 fallback.
	caps.Tonemap = detectTonemap(ffmpegPath, filters, pref != string(HWNone))

	if pref == string(HWNone) {
		log.Printf("[hwaccel] GPU encoding disabled by preference; selected encoder=libx264 toneMapper=%s",
			effectiveTonemapName(caps))
		return caps
	}

	var candidates []HWAccelKind
	switch pref {
	case "auto":
		candidates = autoEncodeCandidates(encoders)
	case string(HWNVENC):
		candidates = []HWAccelKind{HWNVENC}
	case string(HWQSV):
		candidates = []HWAccelKind{HWQSV}
	case string(HWVAAPI):
		candidates = []HWAccelKind{HWVAAPI}
	case string(HWVideoToolbox):
		candidates = []HWAccelKind{HWVideoToolbox}
	default:
		log.Printf("[hwaccel] unsupported hardware acceleration preference=%q; using libx264", pref)
		return caps
	}

	for _, kind := range candidates {
		device, ok, reason := hwEncoderUsable(ffmpegPath, kind, encoders)
		if !ok {
			log.Printf("[hwaccel] encoder candidate rejected: kind=%s reason=%s", kind, reason)
			continue
		}
		caps.Encode = kind
		caps.EncodeDevice = device
		log.Printf("[hwaccel] encoder candidate selected: kind=%s device=%q", kind, device)
		return caps
	}

	log.Printf("[hwaccel] no usable hardware encoder found for preference=%s candidates=%v; using libx264", pref, candidates)
	return caps
}

// autoEncodeCandidates orders the "auto" preference probes. NVENC and QSV/VAAPI
// are the common Docker passthrough cases; VideoToolbox covers macOS hosts.
// Candidacy follows the encoder the configured ffmpeg actually reports rather
// than this process's GOOS, so a build that exposes VideoToolbox is always
// tried first. Every candidate still has to pass a real test encode.
func autoEncodeCandidates(encoders map[string]bool) []HWAccelKind {
	candidates := []HWAccelKind{HWNVENC, HWQSV, HWVAAPI}
	if encoders[hwEncoderName(HWVideoToolbox)] || runtime.GOOS == "darwin" {
		candidates = append([]HWAccelKind{HWVideoToolbox}, candidates...)
	}
	return candidates
}

// detectTonemap returns the best verified tone-mapping implementation.
func detectTonemap(ffmpegPath string, filters map[string]bool, allowGPU bool) string {
	if !allowGPU {
		log.Printf("[hwaccel] GPU tone mapping disabled by hardware acceleration preference")
	} else if !filters["libplacebo"] {
		log.Printf("[hwaccel] tone mapper candidate unavailable: kind=libplacebo reason=filter not present in FFmpeg")
	} else if libplaceboUsable(ffmpegPath) {
		log.Printf("[hwaccel] tone mapper selected: kind=libplacebo")
		return "libplacebo"
	}
	if allowGPU {
		if !filters["tonemap_opencl"] {
			log.Printf("[hwaccel] tone mapper candidate unavailable: kind=opencl reason=filter not present in FFmpeg")
		} else if openclTonemapUsable(ffmpegPath) {
			log.Printf("[hwaccel] tone mapper selected: kind=opencl")
			return "opencl"
		}
	}
	if filters["zscale"] {
		log.Printf("[hwaccel] tone mapper selected: kind=zscale execution=cpu")
		return "zscale"
	}
	log.Printf("[hwaccel] no usable tone mapper found; HDR/DV web transcodes will not be tone mapped")
	return ""
}

// libplaceboUsable verifies a Vulkan device initializes and the libplacebo
// filter runs on a real GPU. Mesa's Lavapipe/llvmpipe software Vulkan device
// can pass a tiny functional probe but is far too slow for real-time 4K HLS.
func libplaceboUsable(ffmpegPath string) bool {
	if softwareVulkanForcedByEnvironment() {
		log.Printf("[hwaccel] tone mapper candidate rejected: kind=libplacebo reason=software Vulkan forced by environment")
		return false
	}

	ok, output, err := runFilterProbeWithOutput(ffmpegPath,
		[]string{"-init_hw_device", "vulkan=vk", "-filter_hw_device", "vk"},
		"color=c=black:s=128x128:d=0.1",
		"libplacebo=format=yuv420p",
		"verbose")
	if !ok {
		log.Printf("[hwaccel] tone mapper candidate rejected: kind=libplacebo reason=probe failed error=%v output=%q",
			err, compactProbeOutput(output))
		return false
	}
	if vulkanProbeUsesSoftwareRenderer(output) {
		log.Printf("[hwaccel] tone mapper candidate rejected: kind=libplacebo reason=software Vulkan renderer output=%q",
			compactProbeOutput(output))
		return false
	}
	log.Printf("[hwaccel] tone mapper probe passed: kind=libplacebo")
	return true
}

// openclTonemapUsable verifies an OpenCL device initializes and tonemap_opencl runs.
func openclTonemapUsable(ffmpegPath string) bool {
	ok, output, err := runFilterProbeWithOutput(ffmpegPath,
		[]string{"-init_hw_device", "opencl=ocl", "-filter_hw_device", "ocl"},
		"color=c=black:s=128x128:d=0.1,format=yuv420p10le,setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc",
		"format=p010le,hwupload,tonemap_opencl=tonemap=hable:t=bt709:m=bt709:p=bt709:format=nv12,hwdownload,format=nv12",
		"error")
	if !ok {
		log.Printf("[hwaccel] tone mapper candidate rejected: kind=opencl reason=probe failed error=%v output=%q",
			err, compactProbeOutput(output))
		return false
	}
	log.Printf("[hwaccel] tone mapper probe passed: kind=opencl")
	return true
}

func runFilterProbeWithOutput(ffmpegPath string, globalArgs []string, lavfiSrc, filter, logLevel string) (bool, string, error) {
	if strings.TrimSpace(ffmpegPath) == "" {
		return false, "", fmt.Errorf("FFmpeg path is empty")
	}
	args := append([]string{"-hide_banner", "-loglevel", logLevel}, globalArgs...)
	args = append(args, "-f", "lavfi", "-i", lavfiSrc, "-vf", filter, "-frames:v", "1", "-f", "null", "-")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, ffmpegPath, args...).CombinedOutput()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return err == nil, string(output), err
}

func softwareVulkanForcedByEnvironment() bool {
	icd := strings.ToLower(os.Getenv("VK_ICD_FILENAMES"))
	if strings.Contains(icd, "lavapipe") || strings.Contains(icd, "lvp_icd") {
		return true
	}
	return strings.TrimSpace(os.Getenv("LIBGL_ALWAYS_SOFTWARE")) == "1"
}

func vulkanProbeUsesSoftwareRenderer(output string) bool {
	lower := strings.ToLower(output)
	for _, marker := range []string{
		"lavapipe",
		"llvmpipe",
		"software rasterizer",
		"device type: cpu",
		"device_type: cpu",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// pictureFilter is Filter without the upload to a hardware encoder.
func (p videoEncodePlan) pictureFilter() string {
	if p.Upload == "" {
		return p.Filter
	}
	return strings.TrimSuffix(strings.TrimSuffix(p.Filter, p.Upload), ",")
}
