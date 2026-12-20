package handlers

import (
	"fmt"
	"strings"
)

// Picture subtitles (PGS, VobSub, DVB) have no text form. A client that
// cannot draw them gets them as part of the picture, which needs an encode.

// burnPlan is a picture subtitle drawn into an encode, decided once per run:
// the -map of the video ([vburned]) and the filter graph making it go
// together.
type burnPlan struct {
	input  string // the subtitle's input pad, "" for none
	canvas string // -canvas_size for the subtitle, "" to let ffmpeg take it
	// width and height are the picture's size where the subtitle is drawn:
	// after the encoder's scaling, 0 when unknown.
	width, height int
}

// burnSubtitlePlan returns the plan for the subtitle a client asked to burn
// in. boxW and boxH are the box the encode fits the picture into (0: none).
func burnSubtitlePlan(probe *UnifiedProbeResult, caps *HLSClientCaps, boxW, boxH int) burnPlan {
	if probe == nil || caps == nil || caps.BurnSubtitle <= 0 {
		return burnPlan{}
	}
	for _, st := range probe.SubtitleStreams {
		if st.Index != caps.BurnSubtitle || !st.IsBitmap {
			continue
		}
		spec := st.Map
		if spec == "" {
			spec = fmt.Sprintf("0:%d", st.Index)
		}
		plan := burnPlan{input: "[" + spec + "]", canvas: pictureSubtitleCanvas(st)}
		plan.width, plan.height = fitInBox(probe.VideoWidth, probe.VideoHeight, boxW, boxH)
		return plan
	}
	return burnPlan{}
}

// pictureSubtitleCanvas is the canvas a subtitle's positions refer to. A PGS
// track whose first subtitle comes after what ffmpeg probes has no size, and
// ffmpeg may then take the video's: a film whose black bars were cut off
// (1920x800) would lose every subtitle below it. Blu-ray subtitles are
// 1920x1080, also those kept in 720p encodes.
func pictureSubtitleCanvas(st subtitleStreamInfo) string {
	switch {
	case st.Width > 0 && st.Height > 0:
		return fmt.Sprintf("%dx%d", st.Width, st.Height)
	case st.Codec == "hdmv_pgs_subtitle":
		return "1920x1080"
	}
	return "" // VobSub carries its size; DVB says it or is 720x576
}

// fitInBox is the size scale's force_original_aspect_ratio=decrease gives a
// picture in a box (rounded down to even), the picture's own without one.
func fitInBox(w, h, boxW, boxH int) (int, int) {
	if w <= 0 || h <= 0 || boxW <= 0 || boxH <= 0 || (w <= boxW && h <= boxH) {
		return w, h
	}
	if w*boxH > h*boxW { // wider than the box
		return boxW &^ 1, (h * boxW / w) &^ 1
	}
	return (w * boxH / h) &^ 1, boxH &^ 1
}

// burnSubtitleFilter is the -filter_complex drawing the subtitle into the
// video. The subtitle comes after the encoder's picture filters (scaling,
// tone mapping), so it keeps its colours on an HDR source, and before what
// times or uploads the frames (a timeline reset, the upload to a hardware
// encoder). Its canvas is fitted into the picture: it is taller than a film
// whose black bars were cut off.
func burnSubtitleFilter(probe *UnifiedProbeResult, burn burnPlan, picture, after string) string {
	var graph []string
	video, subtitle := "["+probe.videoMapSpec()+"]", burn.input
	if picture != "" {
		graph = append(graph, video+picture+"[pic]")
		video = "[pic]"
	}
	if burn.width > 0 && burn.height > 0 {
		graph = append(graph, fmt.Sprintf("%sscale=%d:%d:force_original_aspect_ratio=decrease[sub]", subtitle, burn.width, burn.height))
		subtitle = "[sub]"
	}
	if after == "" {
		after = "null"
	}
	graph = append(graph, video+subtitle+"overlay=x=(W-w)/2:y=H-h:eof_action=pass:format=auto,"+after+"[vburned]")
	return strings.Join(graph, ";")
}
