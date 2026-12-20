package handlers

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// hwEncoderUsable reports whether the given backend's H.264 encoder exists and
// passes a quick null test-encode (which confirms a working device — this is
// what makes Docker /dev passthrough detection reliable rather than assumed).
func hwEncoderUsable(ffmpegPath string, kind HWAccelKind, encoders map[string]bool) (device string, ok bool, reason string) {
	encoder := hwEncoderName(kind)
	if encoder == "" {
		return "", false, "no FFmpeg encoder mapping"
	}
	if !encoders[encoder] {
		return "", false, fmt.Sprintf("%s not present in FFmpeg", encoder)
	}

	switch kind {
	case HWVAAPI:
		if runtime.GOOS != "linux" {
			return "", false, "VAAPI requires a Linux render device"
		}
		fallthrough
	case HWQSV:
		if kind == HWQSV && runtime.GOOS == "windows" {
			break // FFmpeg discovers the Windows QSV device through its native runtime.
		}
		if kind == HWQSV && runtime.GOOS != "linux" {
			return "", false, "QSV device discovery is unsupported on this operating system"
		}
		// Require the render node to exist before even attempting the probe.
		if _, err := os.Stat(vaapiDefaultDevice); err != nil {
			return "", false, fmt.Sprintf("render device %s unavailable: %v", vaapiDefaultDevice, err)
		}
		device = vaapiDefaultDevice
	}

	args := []string{"-hide_banner", "-loglevel", "error"}
	switch kind {
	case HWVAAPI:
		args = append(args, "-vaapi_device", device,
			"-f", "lavfi", "-i", "color=c=black:s=128x128:d=0.1",
			"-vf", "format=nv12,hwupload", "-c:v", encoder)
	case HWQSV:
		args = append(args, "-init_hw_device", qsvDeviceInitArg(device), "-filter_hw_device", "hw",
			"-f", "lavfi", "-i", "color=c=black:s=1280x720:d=0.1",
			"-vf", "format=nv12,hwupload=extra_hw_frames=16,format=qsv", "-c:v", encoder)
	default:
		args = append(args, "-f", "lavfi", "-i", "color=c=black:s=1280x720:d=0.1",
			"-c:v", encoder)
	}
	args = append(args, "-frames:v", "1", "-f", "null", "-")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, ffmpegPath, args...).CombinedOutput()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		return "", false, fmt.Sprintf("test encode failed: %v; output=%q", err, compactProbeOutput(string(output)))
	}
	return device, true, "test encode passed"
}

func qsvDeviceInitArg(device string) string {
	if device == "" {
		return "qsv=hw"
	}
	return "qsv=hw:" + device
}

const maxProbeOutputLogBytes = 2048

func compactProbeOutput(output string) string {
	compact := strings.Join(strings.Fields(output), " ")
	if compact == "" {
		return "<no output>"
	}
	if len(compact) > maxProbeOutputLogBytes {
		return compact[:maxProbeOutputLogBytes] + "...[truncated]"
	}
	return compact
}

func hwEncoderName(kind HWAccelKind) string {
	switch kind {
	case HWNVENC:
		return "h264_nvenc"
	case HWQSV:
		return "h264_qsv"
	case HWVAAPI:
		return "h264_vaapi"
	case HWVideoToolbox:
		return "h264_videotoolbox"
	default:
		return ""
	}
}

// ffmpegEncoderSet returns the set of encoder names reported by ffmpeg.
func ffmpegEncoderSet(ffmpegPath string) map[string]bool {
	return ffmpegTokenSet(ffmpegPath, "-encoders")
}

// ffmpegFilterSet returns the set of filter names reported by ffmpeg.
func ffmpegFilterSet(ffmpegPath string) map[string]bool {
	return ffmpegTokenSet(ffmpegPath, "-filters")
}

// ffmpegTokenSet runs `ffmpeg -hide_banner <listFlag>` and extracts the second
// whitespace-separated token of each capability line (the encoder/filter name).
func ffmpegTokenSet(ffmpegPath, listFlag string) map[string]bool {
	set := make(map[string]bool)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpegPath, "-hide_banner", listFlag)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		log.Printf("[hwaccel] FFmpeg capability query failed: flag=%s ffmpeg=%q error=%v output=%q",
			listFlag, ffmpegPath, err, compactProbeOutput(out.String()))
		return set
	}
	for _, line := range strings.Split(out.String(), "\n") {
		fields := strings.Fields(line)
		// Capability lines look like " V..... h264_nvenc  NVIDIA NVENC ...".
		// The first field is the flags column, the second is the name.
		if len(fields) < 2 {
			continue
		}
		flags := fields[0]
		// Skip header/separator lines (flags column is letters/dots only).
		if !looksLikeCapabilityFlags(flags) {
			continue
		}
		set[fields[1]] = true
	}
	return set
}

func looksLikeCapabilityFlags(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r == '.' {
			continue
		}
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') {
			continue
		}
		return false
	}
	return true
}

// buildVideoEncodePlan assembles the ffmpeg arguments for a web transcode given
// the detected capabilities and whether the source is HDR/DV (tonemapNeeded).
// sourceTransfer is optional for compatibility with callers that have no probe
// metadata; those sources conservatively default to PQ.
func buildVideoEncodePlan(caps HWAccelCaps, tonemapNeeded bool, sourceTransfer ...string) videoEncodePlan {
	return buildVideoEncodePlanWithLimits(caps, tonemapNeeded, 0, 0, 0, sourceTransfer...)
}

func buildVideoEncodePlanWithLimits(
	caps HWAccelCaps,
	tonemapNeeded bool,
	maxWidth, maxHeight, maxFPS int,
	sourceTransfer ...string,
) videoEncodePlan {
	plan := videoEncodePlan{Kind: caps.Encode}

	// VAAPI/QSV encoders need their own filter hardware device for the hwupload
	// step, which conflicts with a second (Vulkan/OpenCL) device for GPU tone
	// mapping. To stay robust we tone map on the CPU (zscale) for those encoders
	// and reserve the GPU tone-map filters for encoders that consume system
	// memory frames (NVENC / VideoToolbox / libx264).
	tonemapImpl := caps.Tonemap
	if caps.Encode == HWVAAPI || caps.Encode == HWQSV {
		if caps.Zscale {
			tonemapImpl = "zscale"
		} else {
			tonemapImpl = ""
		}
	}
	var filters []string
	if maxWidth > 0 && maxHeight > 0 {
		// Fit inside the receiver's decode box before tone mapping and hardware
		// upload. The min() bounds prevent upscaling; the aspect-ratio and
		// divisibility options keep the output valid for 4:2:0 H.264 encoders.
		filters = append(filters, fmt.Sprintf(
			"scale=w='min(%d,iw)':h='min(%d,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2",
			maxWidth,
			maxHeight,
		))
	}
	if maxFPS > 0 {
		// Cap high-frame-rate input without duplicating lower-rate frames.
		filters = append(filters, fmt.Sprintf("fps='min(source_fps,%d)'", maxFPS))
	}
	if tonemapNeeded && tonemapImpl != "" {
		plan.Tonemap = tonemapImpl
		inputTransfer := "smpte2084"
		if len(sourceTransfer) > 0 && strings.EqualFold(strings.TrimSpace(sourceTransfer[0]), "arib-std-b67") {
			inputTransfer = "arib-std-b67"
		}
		inputColorParams := "setparams=range=tv:color_primaries=bt2020:color_trc=" + inputTransfer + ":colorspace=bt2020nc"
		plan.Tonemapped = true
		switch tonemapImpl {
		case "libplacebo":
			// GPU tone mapping via libplacebo (Vulkan). Applies the Dolby Vision
			// RPU when present; output is downloaded to system-memory yuv420p.
			plan.GlobalArgs = append(plan.GlobalArgs, "-init_hw_device", "vulkan=vk", "-filter_hw_device", "vk")
			filters = append(filters,
				"libplacebo=tonemapping=bt.2390:colorspace=bt709:color_primaries=bt709:color_trc=bt709:range=tv:apply_dolbyvision=true:format=yuv420p")
		case "opencl":
			// GPU tone mapping via OpenCL (vendor-neutral, HDR10/HLG). Output is
			// downloaded back to system memory so the encoder stage is independent.
			plan.GlobalArgs = append(plan.GlobalArgs, "-init_hw_device", "opencl=ocl", "-filter_hw_device", "ocl")
			filters = append(filters,
				inputColorParams,
				"format=p010le",
				"hwupload",
				"tonemap_opencl=tonemap=hable:desat=0:t=bt709:m=bt709:p=bt709:format=nv12",
				"hwdownload",
				"format=nv12")
		default: // zscale (CPU, libzimg). Mobius operator with a mild SDR presentation lift.
			filters = append(filters,
				// Some DV8 files omit container-level color metadata even though
				// their base layer is HDR10. Without explicit input properties,
				// zscale aborts with "no path between colorspaces".
				inputColorParams,
				"zscale=t=linear:npl=100",
				"format=gbrpf32le",
				"tonemap=tonemap=mobius:param=0.35:desat=0:peak=1000",
				"zscale=t=bt709:m=bt709:p=bt709:r=tv",
				"eq=brightness=0.03:contrast=1.08:saturation=1.15:gamma=0.98",
				"format=yuv420p")
		}
		// The output is SDR: drop the source's HDR metadata. FFmpeg passes it
		// on to the encoder, and libx264 refuses to open with an HDR10
		// source's content light levels ("content light levels out of
		// range"), so every HDR to SDR transcode failed.
		filters = append(filters,
			"sidedata=mode=delete:type=CONTENT_LIGHT_LEVEL",
			"sidedata=mode=delete:type=MASTERING_DISPLAY_METADATA")
	}

	// Encoder stage. VAAPI/QSV need their frames uploaded to the device.
	switch caps.Encode {
	case HWNVENC:
		plan.HardwareEncode = true
		if len(filters) == 0 {
			filters = append(filters, "format=yuv420p")
		}
		plan.EncoderArgs = []string{
			"-c:v", "h264_nvenc",
			"-preset", "p4",
			"-tune", "ll",
			"-rc", "vbr",
			"-cq", "23",
			"-profile:v", "high",
			"-pix_fmt", "yuv420p",
		}
	case HWVideoToolbox:
		plan.HardwareEncode = true
		if len(filters) == 0 {
			filters = append(filters, "format=yuv420p")
		}
		plan.EncoderArgs = []string{
			"-c:v", "h264_videotoolbox",
			// Don't carry A53 closed captions into the output: VideoToolbox
			// fails on CC SEI from some WEB-DL HEVC sources ("Unexpected end
			// of SEI NAL Unit parsing size") and aborts the encode. Players
			// use the sidecar subtitle tracks.
			"-a53cc", "0",
			"-realtime", "1",
			"-profile:v", "high",
			"-q:v", "60",
			"-pix_fmt", "yuv420p",
		}
	case HWVAAPI:
		plan.HardwareEncode = true
		plan.GlobalArgs = append(plan.GlobalArgs, "-vaapi_device", caps.EncodeDevice)
		plan.Upload = "format=nv12,hwupload"
		filters = append(filters, plan.Upload)
		plan.EncoderArgs = []string{
			"-c:v", "h264_vaapi",
			"-rc_mode", "CQP",
			"-qp", "23",
			"-profile:v", "high",
		}
	case HWQSV:
		plan.HardwareEncode = true
		plan.GlobalArgs = append(plan.GlobalArgs, "-init_hw_device", qsvDeviceInitArg(caps.EncodeDevice), "-filter_hw_device", "hw")
		plan.Upload = "format=nv12,hwupload=extra_hw_frames=64,format=qsv"
		filters = append(filters, plan.Upload)
		plan.EncoderArgs = []string{
			"-c:v", "h264_qsv",
			"-preset", "veryfast",
			"-global_quality", "23",
			"-profile:v", "high",
		}
	default: // CPU libx264
		if len(filters) == 0 {
			filters = append(filters, "format=yuv420p")
		}
		plan.EncoderArgs = []string{
			"-c:v", "libx264",
			"-preset", "ultrafast",
			"-tune", "zerolatency",
			"-crf", "23",
			"-profile:v", "high",
			"-level", "4.1",
			"-pix_fmt", "yuv420p",
		}
	}
	if maxFPS > 0 {
		plan.EncoderArgs = append(plan.EncoderArgs, "-level:v", "4.1")
	}

	if len(filters) > 0 {
		plan.Filter = strings.Join(filters, ",")
	}
	return plan
}
