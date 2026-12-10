package handlers

import "strconv"

// maxVideoBitrate is the video bitrate the client's streaming limit allows
// (0: no limit).
func (c *HLSClientCaps) maxVideoBitrate() int64 {
	if c == nil || c.MaxVideoBitrate <= 0 {
		return 0
	}
	return c.MaxVideoBitrate
}

// qualityModeBitrateCeiling: above it, encoders in a pure quality mode
// (VAAPI, QSV, VideoToolbox) keep that mode; their H.264 output does not
// reach such a limit.
const qualityModeBitrateCeiling = 40_000_000

// bitrateBox is the largest picture a video bitrate carries watchably
// (0x0: any). Limits get a smaller picture, as on Jellyfin (its resolution
// normalizer keeps 1080p up to 13.5 Mbit/s and 1440p up to 28 Mbit/s).
func bitrateBox(maxBitrate int64) (int, int) {
	switch {
	case maxBitrate <= 0:
		return 0, 0
	case maxBitrate < 1_500_000:
		return 854, 480
	case maxBitrate < 3_000_000:
		return 1280, 720
	case maxBitrate < 13_500_000:
		return 1920, 1080
	case maxBitrate < 28_000_000:
		return 2560, 1440
	}
	return 0, 0
}

// fitBitrateBox narrows an encode box (0x0: none) to the bitrate's box.
func fitBitrateBox(maxWidth, maxHeight int, maxBitrate int64) (int, int) {
	w, h := bitrateBox(maxBitrate)
	if w == 0 {
		return maxWidth, maxHeight
	}
	if maxWidth <= 0 || maxHeight <= 0 {
		return w, h
	}
	return min(maxWidth, w), min(maxHeight, h)
}

// capEncoderBitrate adds a bitrate cap to a video encoder's arguments.
// libx264 keeps its quality target under a VBV ceiling, NVENC its constant
// quality with an average target below the ceiling; VAAPI,
// QSV and VideoToolbox, which only have a quality mode or a bitrate mode,
// switch to a bitrate mode when the cap is low enough to matter.
func capEncoderBitrate(args []string, maxBitrate int64) []string {
	if maxBitrate <= 0 {
		return args
	}
	encoder := ""
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-c:v" {
			encoder = args[i+1]
		}
	}
	rate := strconv.FormatInt(maxBitrate, 10)
	buf := strconv.FormatInt(maxBitrate*2, 10)
	target := strconv.FormatInt(maxBitrate*3/4, 10)
	without := func(drop ...string) []string {
		out := make([]string, 0, len(args))
		for i := 0; i < len(args); i++ {
			skip := false
			for _, d := range drop {
				if args[i] == d && i+1 < len(args) {
					skip = true
				}
			}
			if skip {
				i++
				continue
			}
			out = append(out, args[i])
		}
		return out
	}
	switch encoder {
	case "libx264":
		return append(append([]string(nil), args...), "-maxrate", rate, "-bufsize", buf)
	case "h264_nvenc":
		// Without -b:v NVENC's VBR has no average to aim at and the
		// ceiling alone is not enforced reliably.
		return append(without("-b:v", "-maxrate", "-bufsize"), "-b:v", target, "-maxrate", rate, "-bufsize", buf)
	case "h264_vaapi":
		if maxBitrate > qualityModeBitrateCeiling {
			return args
		}
		return append(without("-rc_mode", "-qp"), "-rc_mode", "VBR", "-b:v", target, "-maxrate", rate, "-bufsize", buf)
	case "h264_qsv":
		if maxBitrate > qualityModeBitrateCeiling {
			return args
		}
		return append(without("-global_quality"), "-b:v", target, "-maxrate", rate, "-bufsize", buf)
	case "h264_videotoolbox":
		if maxBitrate > qualityModeBitrateCeiling {
			return args
		}
		// VideoToolbox turns -maxrate into its data rate limit; -bufsize is
		// ignored there.
		return append(without("-q:v"), "-b:v", target, "-maxrate", rate, "-bufsize", buf)
	}
	return args
}
