package handlers

import (
	"strconv"
	"strings"
	"time"

	"novastream/models"
)

func composeMetadataResponse(meta *ffprobeOutput, sanitizedPath string, plan audioPlan) videoMetadataResponse {
	resp := videoMetadataResponse{
		Path:                sanitizedPath,
		DurationSeconds:     parseFloat(meta.Format.Duration),
		FileSizeBytes:       parseInt64(meta.Format.Size),
		FormatName:          strings.TrimSpace(meta.Format.FormatName),
		FormatLongName:      strings.TrimSpace(meta.Format.FormatLongName),
		FormatBitRate:       parseInt64(meta.Format.BitRate),
		AudioStrategy:       string(plan.mode),
		AudioPlanReason:     plan.reason,
		AudioStreams:        make([]audioStreamSummary, 0),
		Chapters:            make([]chapterSummary, 0),
		VideoStreams:        make([]videoStreamSummary, 0),
		SelectedAudioIndex:  -1,
		SelectedAudioCodec:  "",
		AudioCopySupported:  false,
		NeedsAudioTranscode: plan.mode == audioPlanTranscode,
	}

	if plan.stream != nil {
		resp.SelectedAudioIndex = plan.stream.Index
		resp.SelectedAudioCodec = plan.codec()
	}
	for _, chapter := range meta.Chapters {
		start := parseChapterTime(chapter.StartTime, chapter.Start, chapter.TimeBase)
		end := parseChapterTime(chapter.EndTime, chapter.End, chapter.TimeBase)
		if start < 0 || (end > 0 && end <= start) {
			continue
		}
		if end < 0 {
			end = 0
		}
		resp.Chapters = append(resp.Chapters, chapterSummary{
			Title: normalizeTag(chapter.Tags, "title"),
			Start: start,
			End:   end,
		})
	}

	var copyableFound bool
	for i := range meta.Streams {
		stream := &meta.Streams[i]
		switch strings.ToLower(strings.TrimSpace(stream.CodecType)) {
		case "audio":
			summary := audioStreamSummary{
				Index:         stream.Index,
				CodecName:     strings.TrimSpace(stream.CodecName),
				CodecLongName: strings.TrimSpace(stream.CodecLongName),
				Channels:      stream.Channels,
				SampleRate:    parseInt(stream.SampleRate),
				BitRate:       getStreamBitrate(stream.BitRate, stream.Tags),
				ChannelLayout: strings.TrimSpace(stream.ChannelLayout),
				Profile:       strings.TrimSpace(stream.Profile),
				Language:      normalizeTag(stream.Tags, "language"),
				Title:         normalizeTag(stream.Tags, "title"),
				Disposition:   stream.Disposition,
			}
			codec := strings.ToLower(strings.TrimSpace(stream.CodecName))
			if _, ok := copyableAudioCodecs[codec]; ok {
				summary.CopySupported = true
				copyableFound = true
			}
			resp.AudioStreams = append(resp.AudioStreams, summary)
		case "video":
			hasDV, dvProfile, hdrFormat := detectDolbyVision(stream)
			summary := videoStreamSummary{
				Index:                    stream.Index,
				CodecName:                strings.TrimSpace(stream.CodecName),
				CodecLongName:            strings.TrimSpace(stream.CodecLongName),
				Width:                    stream.Width,
				Height:                   stream.Height,
				BitRate:                  getStreamBitrate(stream.BitRate, stream.Tags),
				PixFmt:                   strings.TrimSpace(stream.PixFmt),
				Profile:                  strings.TrimSpace(stream.Profile),
				Level:                    stream.Level,
				AvgFrameRate:             strings.TrimSpace(stream.AvgFrameRate),
				HasDolbyVision:           hasDV,
				DolbyVisionProfile:       dvProfile,
				DolbyVisionConfiguration: extractDolbyVisionConfiguration(stream),
				HdrFormat:                hdrFormat,
				ColorTransfer:            strings.TrimSpace(stream.ColorTransfer),
				ColorPrimaries:           strings.TrimSpace(stream.ColorPrimaries),
				ColorSpace:               strings.TrimSpace(stream.ColorSpace),
				FieldOrder:               strings.TrimSpace(stream.FieldOrder),
				Interlaced:               models.IsInterlacedFieldOrder(stream.FieldOrder),
			}
			resp.VideoStreams = append(resp.VideoStreams, summary)
		case "subtitle":
			codecName := strings.ToLower(strings.TrimSpace(stream.CodecName))
			// Text-based subtitle codecs that can be converted to WebVTT
			textSubtitleCodecs := map[string]bool{
				"subrip": true, "srt": true, "ass": true, "ssa": true,
				"webvtt": true, "vtt": true, "mov_text": true, "text": true,
				"ttml": true, "sami": true, "microdvd": true, "jacosub": true,
				"mpl2": true, "pjs": true, "realtext": true, "stl": true,
				"subviewer": true, "subviewer1": true, "vplayer": true,
			}
			// Bitmap subtitle codecs (cannot extract to VTT, but native player can render)
			bitmapSubtitleCodecs := map[string]bool{
				"hdmv_pgs_subtitle": true, "pgssub": true, "pgs": true,
				"dvd_subtitle": true, "dvdsub": true,
				"dvb_subtitle": true, "dvbsub": true,
				"xsub": true,
			}
			isBitmap := bitmapSubtitleCodecs[codecName]
			// Skip completely unknown subtitle formats
			if !textSubtitleCodecs[codecName] && !isBitmap {
				continue
			}
			summary := subtitleStreamSummary{
				Index:         stream.Index,
				CodecName:     strings.TrimSpace(stream.CodecName),
				CodecLongName: strings.TrimSpace(stream.CodecLongName),
				Language:      normalizeTag(stream.Tags, "language"),
				Title:         normalizeTag(stream.Tags, "title"),
				Disposition:   stream.Disposition,
				IsBitmap:      isBitmap,
			}
			resp.SubtitleStreams = append(resp.SubtitleStreams, summary)
		}
	}

	resp.AudioCopySupported = copyableFound
	if !copyableFound && len(resp.AudioStreams) > 0 {
		resp.Notes = append(resp.Notes, "source audio codec requires transcoding for MP4 playback")
	}
	if len(resp.AudioStreams) == 0 {
		resp.Notes = append(resp.Notes, "no audio streams detected by ffprobe")
	}
	if plan.mode == audioPlanNone {
		resp.Notes = append(resp.Notes, "transmux will proceed without an audio track")
	}

	// Select default subtitle track (prefer forced, then default disposition)
	resp.SelectedSubtitleIndex = -1
	for _, sub := range resp.SubtitleStreams {
		if sub.Disposition != nil {
			if forced, ok := sub.Disposition["forced"]; ok && forced > 0 {
				resp.SelectedSubtitleIndex = sub.Index
				break
			}
		}
	}
	if resp.SelectedSubtitleIndex == -1 {
		for _, sub := range resp.SubtitleStreams {
			if sub.Disposition != nil {
				if def, ok := sub.Disposition["default"]; ok && def > 0 {
					resp.SelectedSubtitleIndex = sub.Index
					break
				}
			}
		}
	}

	return resp
}

func parseChapterTime(decimal string, ticks int64, timeBase string) float64 {
	if strings.TrimSpace(decimal) != "" {
		if value, err := strconv.ParseFloat(decimal, 64); err == nil && value >= 0 {
			return value
		}
	}
	parts := strings.Split(strings.TrimSpace(timeBase), "/")
	if len(parts) != 2 {
		return -1
	}
	numerator, errNumerator := strconv.ParseFloat(parts[0], 64)
	denominator, errDenominator := strconv.ParseFloat(parts[1], 64)
	if errNumerator != nil || errDenominator != nil || denominator == 0 {
		return -1
	}
	value := float64(ticks) * numerator / denominator
	if value < 0 {
		return -1
	}
	return value
}

func normalizeTag(tags map[string]string, key string) string {
	if tags == nil {
		return ""
	}
	return strings.TrimSpace(tags[key])
}

func parseFloat(value string) float64 {
	if strings.TrimSpace(value) == "" {
		return 0
	}
	v, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0
	}
	return v
}

func parseInt(value string) int {
	v, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return 0
	}
	return v
}

func parseInt64(value string) int64 {
	v, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// getStreamBitrate extracts bitrate from ffprobe stream data.
// FFprobe doesn't always populate the bit_rate field, but MKV containers
// often have BPS (bits per second) in the stream tags from mkvmerge statistics.
func getStreamBitrate(bitRate string, tags map[string]string) int64 {
	// Try standard bit_rate field first
	if br := parseInt64(bitRate); br > 0 {
		return br
	}
	// Fall back to MKV BPS tag if available
	if tags != nil {
		if bps := parseInt64(tags["BPS"]); bps > 0 {
			return bps
		}
	}
	return 0
}

type audioPlanMode string

const (
	audioPlanCopy      audioPlanMode = "copy"
	audioPlanTranscode audioPlanMode = "transcode"
	audioPlanNone      audioPlanMode = "none"
	audioPlanFallback  audioPlanMode = "fallback"
)

type audioPlan struct {
	mode   audioPlanMode
	stream *ffprobeStream
	reason string
}

func (p audioPlan) codec() string {
	if p.stream == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(p.stream.CodecName))
}

type transmuxPlan struct {
	args []string
	// container is the muxer the args write to and the Content-Type the response
	// must advertise. Zero value is the fragmented MP4 output.
	container          transmuxContainer
	audio              audioPlan
	videoMap           string
	videoCodec         string
	hasDolbyVision     bool
	dolbyVisionProfile string
	usedProbe          bool
	movflags           string
	duration           float64
}

type ffprobeOutput struct {
	Streams  []ffprobeStream  `json:"streams"`
	Chapters []ffprobeChapter `json:"chapters"`
	Format   ffprobeFormat    `json:"format"`
}

type ffprobeChapter struct {
	ID        int               `json:"id"`
	TimeBase  string            `json:"time_base"`
	Start     int64             `json:"start"`
	StartTime string            `json:"start_time"`
	End       int64             `json:"end"`
	EndTime   string            `json:"end_time"`
	Tags      map[string]string `json:"tags"`
}

type ffprobeStream struct {
	Index          int               `json:"index"`
	ID             string            `json:"id"`
	CodecType      string            `json:"codec_type"`
	CodecName      string            `json:"codec_name"`
	CodecLongName  string            `json:"codec_long_name"`
	Channels       int               `json:"channels"`
	SampleRate     string            `json:"sample_rate"`
	BitRate        string            `json:"bit_rate"`
	ChannelLayout  string            `json:"channel_layout"`
	Tags           map[string]string `json:"tags"`
	Disposition    map[string]int    `json:"disposition"`
	Width          int               `json:"width"`
	Height         int               `json:"height"`
	PixFmt         string            `json:"pix_fmt"`
	Profile        string            `json:"profile"`
	Level          int               `json:"level"`
	AvgFrameRate   string            `json:"avg_frame_rate"`
	ExtradataSize  *int              `json:"extradata_size"`
	ColorSpace     string            `json:"color_space"`
	ColorTransfer  string            `json:"color_transfer"`
	ColorPrimaries string            `json:"color_primaries"`
	FieldOrder     string            `json:"field_order"`
	SideDataList   []ffprobeSideData `json:"side_data_list"`
}

type ffprobeSideData struct {
	SideDataType string `json:"side_data_type"`
	// DOVI configuration record fields
	DVVersionMajor            int `json:"dv_version_major,omitempty"`
	DVVersionMinor            int `json:"dv_version_minor,omitempty"`
	DVProfile                 int `json:"dv_profile,omitempty"`
	DVLevel                   int `json:"dv_level,omitempty"`
	RPUPresentFlag            int `json:"rpu_present_flag,omitempty"`
	ELPresentFlag             int `json:"el_present_flag,omitempty"`
	BLPresentFlag             int `json:"bl_present_flag,omitempty"`
	DVBLSignalCompatibilityID int `json:"dv_bl_signal_compatibility_id,omitempty"`
}

type ffprobeFormat struct {
	Filename       string `json:"filename"`
	NbStreams      int    `json:"nb_streams"`
	FormatName     string `json:"format_name"`
	FormatLongName string `json:"format_long_name"`
	Duration       string `json:"duration"`
	Size           string `json:"size"`
	BitRate        string `json:"bit_rate"`
}

type audioStreamSummary struct {
	Index         int            `json:"index"`
	CodecName     string         `json:"codecName"`
	CodecLongName string         `json:"codecLongName,omitempty"`
	Channels      int            `json:"channels,omitempty"`
	SampleRate    int            `json:"sampleRate,omitempty"`
	BitRate       int64          `json:"bitRate,omitempty"`
	ChannelLayout string         `json:"channelLayout,omitempty"`
	Profile       string         `json:"profile,omitempty"`
	Language      string         `json:"language,omitempty"`
	Title         string         `json:"title,omitempty"`
	Disposition   map[string]int `json:"disposition,omitempty"`
	CopySupported bool           `json:"copySupported"`
}

type videoStreamSummary struct {
	Index                    int                              `json:"index"`
	CodecName                string                           `json:"codecName"`
	CodecLongName            string                           `json:"codecLongName,omitempty"`
	Width                    int                              `json:"width,omitempty"`
	Height                   int                              `json:"height,omitempty"`
	BitRate                  int64                            `json:"bitRate,omitempty"`
	PixFmt                   string                           `json:"pixFmt,omitempty"`
	Profile                  string                           `json:"profile,omitempty"`
	Level                    int                              `json:"level,omitempty"`
	AvgFrameRate             string                           `json:"avgFrameRate,omitempty"`
	HasDolbyVision           bool                             `json:"hasDolbyVision"`
	DolbyVisionProfile       string                           `json:"dolbyVisionProfile,omitempty"`
	DolbyVisionConfiguration *models.DolbyVisionConfiguration `json:"dolbyVisionConfiguration,omitempty"`
	HdrFormat                string                           `json:"hdrFormat,omitempty"`
	// HDR color metadata for HDR10 detection
	ColorTransfer  string `json:"colorTransfer,omitempty"`
	ColorPrimaries string `json:"colorPrimaries,omitempty"`
	ColorSpace     string `json:"colorSpace,omitempty"`
	// FieldOrder is ffprobe's field_order (progressive, tt, bb, tb, bt); Interlaced is true
	// for the interlaced ones.
	FieldOrder string `json:"fieldOrder,omitempty"`
	Interlaced bool   `json:"interlaced,omitempty"`
}

type subtitleStreamSummary struct {
	Index         int            `json:"index"`
	CodecName     string         `json:"codecName"`
	CodecLongName string         `json:"codecLongName,omitempty"`
	Language      string         `json:"language,omitempty"`
	Title         string         `json:"title,omitempty"`
	Disposition   map[string]int `json:"disposition,omitempty"`
	IsBitmap      bool           `json:"isBitmap,omitempty"` // True for PGS, HDMV, DVD subtitles (can't extract to VTT)
}

type chapterSummary struct {
	Title string  `json:"title,omitempty"`
	Start float64 `json:"start"`
	End   float64 `json:"end,omitempty"`
}

type videoMetadataResponse struct {
	Path                  string                  `json:"path"`
	DurationSeconds       float64                 `json:"durationSeconds"`
	FileSizeBytes         int64                   `json:"fileSizeBytes,omitempty"`
	FormatName            string                  `json:"formatName,omitempty"`
	FormatLongName        string                  `json:"formatLongName,omitempty"`
	FormatBitRate         int64                   `json:"formatBitRate,omitempty"`
	AudioStreams          []audioStreamSummary    `json:"audioStreams"`
	VideoStreams          []videoStreamSummary    `json:"videoStreams"`
	SubtitleStreams       []subtitleStreamSummary `json:"subtitleStreams"`
	AudioStrategy         string                  `json:"audioStrategy"`
	AudioPlanReason       string                  `json:"audioPlanReason,omitempty"`
	SelectedAudioIndex    int                     `json:"selectedAudioIndex"`
	SelectedAudioCodec    string                  `json:"selectedAudioCodec,omitempty"`
	AudioCopySupported    bool                    `json:"audioCopySupported"`
	Chapters              []chapterSummary        `json:"chapters"`
	NeedsAudioTranscode   bool                    `json:"needsAudioTranscode"`
	SelectedSubtitleIndex int                     `json:"selectedSubtitleIndex"`
	Notes                 []string                `json:"notes,omitempty"`
}

// cachedMetadataEntry stores a metadata response with expiration time
type cachedMetadataEntry struct {
	response  *videoMetadataResponse
	expiresAt time.Time
}

// metadataCacheTTL is the TTL for cached metadata responses (2 hours, same as probe cache)
const metadataCacheTTL = 2 * time.Hour
