package handlers

import (
	"bytes"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Cues are a text subtitle written by the run that makes the segments. A
// client whose segments carry the subtitle needs the cues of a segment with
// the segment; reading them out of the file on their own takes as long as
// reading the file, which for a remote title is minutes.

// hlsCuesFile is the name the cues are served under.
const hlsCuesFile = "cues"

// cuesOutputArgs is the output for the cues of the subtitle the client asked
// for, nil without one. Their times are the title's. Every run writes a file
// of its own: the segments of earlier runs are kept, and so are their cues.
func (tr *transcodeRun) cuesOutputArgs() []string {
	caps := tr.session.ClientCaps
	if caps == nil || caps.TextSubtitle <= 0 {
		return nil
	}
	st, ok := selectedTextSubtitleStream(tr.subtitleStreams, caps.TextSubtitle)
	if !ok {
		log.Printf("[hls] session %s: subtitle %d has no cues: it is no text subtitle of the file", tr.session.ID, caps.TextSubtitle)
		return nil
	}
	spec := st.Map
	if spec == "" {
		spec = fmt.Sprintf("0:%d", st.Index)
	}
	args := []string{"-avoid_negative_ts", "disabled"}
	if tr.stableCastMode && tr.castSegmentStartNumber > 0 {
		args = append(args, "-output_ts_offset", fmt.Sprintf("%.3f", float64(tr.castSegmentStartNumber)*hlsSegmentDuration))
	}
	args = append(args, "-map", spec)
	format, codec := "srt", "subrip"
	switch strings.ToLower(st.Codec) {
	case "ttml": // FFmpeg cannot read it, and would not begin at all
		log.Printf("[hls] session %s: subtitle %d has no cues: it is TTML", tr.session.ID, caps.TextSubtitle)
		return nil
	case "ass":
		// Without -ignore_readorder the muxer holds a line back until the
		// ones written before it in the script have come.
		format, codec = "ass", "copy"
	case "ssa":
		format, codec = "ass", "ass"
	case "subrip", "srt":
		codec = "copy"
	}
	args = append(args, "-c:s", codec, "-flush_packets", "1", "-f", format)
	if format == "ass" {
		args = append(args, "-ignore_readorder", "1")
	}
	return append(args, filepath.Join(tr.session.OutputDir, "cues-"+strconv.FormatInt(time.Now().UnixNano(), 10)+"."+format))
}

// serveCues sends the cues all runs of the session have written so far. There
// may be none yet, and some may be there twice.
func (m *HLSManager) serveCues(w http.ResponseWriter, session *HLSSession) {
	files, _ := filepath.Glob(filepath.Join(session.OutputDir, "cues-*"))
	var body bytes.Buffer
	for _, file := range files {
		if b, err := os.ReadFile(file); err == nil && len(b) > 0 {
			body.Write(b)
			body.WriteString("\n\n")
		}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(body.Len()))
	_, _ = w.Write(body.Bytes())
}
