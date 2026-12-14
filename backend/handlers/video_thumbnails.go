package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	thumbnailDefaultIntervalSec = 60
	thumbnailMinIntervalSec     = 30
	thumbnailMaxCount           = 120
	thumbnailDefaultWorkers     = 1
	thumbnailMaxWorkers         = 8
	thumbnailWidth              = 640
	thumbnailFrameTimeout       = 45 * time.Second
	thumbnailFilterVersion      = 17
	thumbnailMinJPEGBytes       = 800
	thumbnailLibplaceboRuntime  = "libplacebo_runtime"
	thumbnailRateLimitRetries   = 2
	thumbnailRateLimitInitial   = 5 * time.Second
	thumbnailRateLimitMax       = 2 * time.Minute
	thumbnailDeferredFillDelay  = 10 * time.Second
)

type ThumbnailManager struct {
	baseDir      string
	ffmpegPath   string
	sourceBridge *thumbnailSourceBridge

	mu               sync.Mutex
	inFlight         map[string]struct{}
	filterOnce       sync.Once
	filterCaps       map[string]bool
	filterCapsErr    error
	protocolOnce     sync.Once
	sharedProtocol   bool
	protocolErr      error
	httpOptionsOnce  sync.Once
	httpInputOptions []string
	prewarmMu        sync.Mutex
	prewarmed        map[string]time.Time
}

type thumbnailToneMapMode string

const (
	thumbnailToneMapNone        thumbnailToneMapMode = "none"
	thumbnailToneMapLibplacebo  thumbnailToneMapMode = "libplacebo"
	thumbnailToneMapZscale      thumbnailToneMapMode = "zscale"
	thumbnailToneMapFFmpeg      thumbnailToneMapMode = "ffmpeg"
	thumbnailToneMapUnsupported thumbnailToneMapMode = "unsupported"
)

type thumbnailManifest struct {
	Key         string             `json:"key"`
	Status      string             `json:"status"`
	Phase       string             `json:"phase,omitempty"`
	PathHash    string             `json:"pathHash"`
	DurationSec float64            `json:"durationSec"`
	IntervalSec int                `json:"intervalSec"`
	Generated   int                `json:"generated"`
	Total       int                `json:"total"`
	UpdatedAt   time.Time          `json:"updatedAt"`
	Error       string             `json:"error,omitempty"`
	ToneMapped  bool               `json:"toneMapped,omitempty"`
	ToneMapMode string             `json:"toneMapMode,omitempty"`
	DVProfile   string             `json:"dvProfile,omitempty"`
	FilterVer   int                `json:"filterVersion,omitempty"`
	Thumbnails  []thumbnailDetails `json:"thumbnails"`
}

type thumbnailDetails struct {
	TimeSec float64 `json:"timeSec"`
	File    string  `json:"file"`
}

type thumbnailStatusResponse struct {
	Key         string             `json:"key"`
	Status      string             `json:"status"`
	Phase       string             `json:"phase,omitempty"`
	DurationSec float64            `json:"durationSec"`
	IntervalSec int                `json:"intervalSec"`
	Generated   int                `json:"generated"`
	Total       int                `json:"total"`
	UpdatedAt   time.Time          `json:"updatedAt"`
	Error       string             `json:"error,omitempty"`
	ToneMapped  bool               `json:"toneMapped,omitempty"`
	ToneMapMode string             `json:"toneMapMode,omitempty"`
	DVProfile   string             `json:"dvProfile,omitempty"`
	FilterVer   int                `json:"filterVersion,omitempty"`
	Thumbnails  []thumbnailURLItem `json:"thumbnails"`
}

type thumbnailURLItem struct {
	TimeSec float64 `json:"timeSec"`
	URL     string  `json:"url"`
}

type thumbnailJob struct {
	TimeSec    float64
	FileName   string
	OutputPath string
}

type thumbnailTarget struct {
	TimeSec  float64
	Priority bool
	Index    int
}

type thumbnailResult struct {
	Details thumbnailDetails
	OK      bool
}

type thumbnailRateLimitCooldown struct {
	mu        sync.Mutex
	nextDelay time.Duration
	until     time.Time
}

func NewThumbnailManager(baseDir, ffmpegPath string) *ThumbnailManager {
	manager := &ThumbnailManager{
		baseDir:      baseDir,
		ffmpegPath:   ffmpegPath,
		sourceBridge: newThumbnailSourceBridge(),
		inFlight:     make(map[string]struct{}),
		prewarmed:    make(map[string]time.Time),
	}
	manager.pruneSharedSourceCache(time.Now())
	return manager
}

func thumbnailKey(cleanPath string) string {
	sum := sha256.Sum256([]byte(cleanPath))
	return hex.EncodeToString(sum[:])[:24]
}

func validThumbnailKey(key string) bool {
	if len(key) != 24 {
		return false
	}
	_, err := hex.DecodeString(key)
	return err == nil
}

func cleanVideoPathParam(raw string) string {
	cleanPath := strings.TrimSpace(raw)
	if strings.HasPrefix(cleanPath, "/webdav/") {
		return strings.TrimPrefix(cleanPath, "/webdav")
	}
	if strings.HasPrefix(cleanPath, "webdav/") {
		return "/" + strings.TrimPrefix(cleanPath, "webdav/")
	}
	return cleanPath
}

func (m *ThumbnailManager) manifestPath(key string) string {
	return filepath.Join(m.baseDir, key, "manifest.json")
}

func (m *ThumbnailManager) readManifest(key string) (*thumbnailManifest, error) {
	data, err := os.ReadFile(m.manifestPath(key))
	if err != nil {
		return nil, err
	}
	var manifest thumbnailManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, err
	}
	return &manifest, nil
}

func (m *ThumbnailManager) writeManifest(manifest *thumbnailManifest) error {
	dir := filepath.Join(m.baseDir, manifest.Key)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	manifest.UpdatedAt = time.Now().UTC()
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "manifest.json.tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "manifest.json"))
}

func thumbnailOutputUsable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() >= thumbnailMinJPEGBytes
}

func (m *ThumbnailManager) manifestFilesComplete(manifest *thumbnailManifest) bool {
	if manifest == nil || manifest.Generated == 0 || len(manifest.Thumbnails) == 0 {
		return false
	}
	dir := filepath.Join(m.baseDir, manifest.Key)
	usable := 0
	for _, thumb := range manifest.Thumbnails {
		if thumbnailOutputUsable(filepath.Join(dir, filepath.Base(thumb.File))) {
			usable++
		}
	}
	return usable == manifest.Generated
}

func thumbnailTimes(durationSec float64, requestedInterval int) (int, []float64) {
	if durationSec <= 0 || math.IsNaN(durationSec) || math.IsInf(durationSec, 0) {
		return thumbnailDefaultIntervalSec, nil
	}
	interval := requestedInterval
	if interval <= 0 {
		interval = thumbnailDefaultIntervalSec
	}
	if interval < thumbnailMinIntervalSec {
		interval = thumbnailMinIntervalSec
	}
	estimated := int(math.Ceil(durationSec / float64(interval)))
	if estimated > thumbnailMaxCount {
		interval = int(math.Ceil(durationSec / float64(thumbnailMaxCount)))
	}

	var times []float64
	for t := float64(interval) / 2; t < durationSec-1; t += float64(interval) {
		times = append(times, math.Round(t*10)/10)
	}
	if len(times) == 0 && durationSec > 5 {
		times = append(times, math.Round((durationSec/2)*10)/10)
	}
	if len(times) > thumbnailMaxCount {
		times = times[:thumbnailMaxCount]
	}
	return interval, times
}

func thumbnailGenerationTargets(durationSec float64, requestedInterval int, chapterTimes []float64) (int, []thumbnailTarget) {
	interval, regularTimes := thumbnailTimes(durationSec, requestedInterval)
	byTime := make(map[float64]bool, len(regularTimes)+len(chapterTimes))
	for _, chapterTime := range thumbnailChapterCaptureTimes(durationSec, chapterTimes) {
		byTime[chapterTime] = true
	}
	for _, regularTime := range regularTimes {
		if _, exists := byTime[regularTime]; !exists {
			byTime[regularTime] = false
		}
	}

	chronological := make([]thumbnailTarget, 0, len(byTime))
	for timestamp, priority := range byTime {
		chronological = append(chronological, thumbnailTarget{TimeSec: timestamp, Priority: priority})
	}
	sort.Slice(chronological, func(i, j int) bool { return chronological[i].TimeSec < chronological[j].TimeSec })
	for index := range chronological {
		chronological[index].Index = index
	}

	ordered := make([]thumbnailTarget, 0, min(len(chronological), thumbnailMaxCount))
	for _, target := range chronological {
		if target.Priority && len(ordered) < thumbnailMaxCount {
			ordered = append(ordered, target)
		}
	}
	for _, target := range chronological {
		if !target.Priority && len(ordered) < thumbnailMaxCount {
			ordered = append(ordered, target)
		}
	}
	return interval, ordered
}

func thumbnailChapterCaptureTimes(durationSec float64, chapterTimes []float64) []float64 {
	starts := make([]float64, 0, len(chapterTimes))
	for _, chapterTime := range chapterTimes {
		if isValidThumbnailTime(chapterTime, durationSec) {
			starts = append(starts, chapterTime)
		}
	}
	sort.Float64s(starts)

	captures := make([]float64, 0, len(starts))
	for index, start := range starts {
		if index > 0 && math.Abs(start-starts[index-1]) < 0.05 {
			continue
		}
		end := durationSec
		if index+1 < len(starts) && starts[index+1] > start {
			end = starts[index+1]
		}
		chapterDuration := end - start
		offset := math.Min(5, math.Max(1, chapterDuration*0.1))
		if offset >= chapterDuration {
			offset = chapterDuration / 2
		}
		captureTime := math.Round((start+offset)*10) / 10
		if isValidThumbnailTime(captureTime, durationSec) {
			captures = append(captures, captureTime)
		}
	}
	return captures
}

func isValidThumbnailTime(timestamp, durationSec float64) bool {
	return timestamp >= 0 && timestamp < durationSec-1 && !math.IsNaN(timestamp) && !math.IsInf(timestamp, 0)
}

func thumbnailNeedsToneMap(metadata *videoMetadataResponse) bool {
	if metadata == nil || len(metadata.VideoStreams) == 0 {
		return false
	}
	stream := metadata.VideoStreams[0]
	if stream.HasDolbyVision || strings.TrimSpace(stream.HdrFormat) != "" {
		return true
	}
	transfer := strings.ToLower(strings.TrimSpace(stream.ColorTransfer))
	return transfer == "smpte2084" || transfer == "arib-std-b67"
}

func isDolbyVisionProfile5(profile string) bool {
	normalized := strings.ToLower(strings.TrimSpace(profile))
	return strings.Contains(normalized, "dvhe.05") || strings.Contains(normalized, "dvh1.05") || strings.Contains(normalized, "profile 5") || normalized == "5"
}

func parseThumbnailDVProfile(r *http.Request) string {
	return strings.TrimSpace(r.URL.Query().Get("dvProfile"))
}

func parseThumbnailToneMapHint(r *http.Request, _ string) bool {
	q := r.URL.Query()
	return parseBoolQuery(q.Get("toneMap")) || parseBoolQuery(q.Get("hdr")) || parseBoolQuery(q.Get("dv"))
}

func parseBoolQuery(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "y", "on":
		return true
	default:
		return false
	}
}

func detectFFmpegVideoFilters(ctx context.Context, ffmpegPath string) (map[string]bool, error) {
	path := strings.TrimSpace(ffmpegPath)
	if path == "" {
		path = "ffmpeg"
	}
	cmd := exec.CommandContext(ctx, path, "-hide_banner", "-filters")
	output, err := cmd.CombinedOutput()
	caps := make(map[string]bool)
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			caps[fields[1]] = true
		}
	}
	if err == nil && caps["libplacebo"] {
		if probeErr := probeFFmpegLibplacebo(ctx, path); probeErr == nil {
			caps[thumbnailLibplaceboRuntime] = true
		} else {
			log.Printf("[thumbnails] ffmpeg libplacebo filter present but runtime probe failed: %v", probeErr)
		}
	}
	return caps, err
}

func probeFFmpegLibplacebo(ctx context.Context, ffmpegPath string) error {
	cmd := exec.CommandContext(
		ctx,
		ffmpegPath,
		"-hide_banner",
		"-loglevel", "error",
		"-f", "lavfi",
		"-i", "color=c=black:s=16x16:d=0.1",
		"-frames:v", "1",
		"-vf", "libplacebo=w=16:h=16:colorspace=bt709:color_primaries=bt709:color_trc=bt709,format=yuv420p",
		"-f", "null",
		"-",
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func (m *ThumbnailManager) ffmpegFilterCaps() map[string]bool {
	m.filterOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		m.filterCaps, m.filterCapsErr = detectFFmpegVideoFilters(ctx, m.ffmpegPath)
		if m.filterCapsErr != nil {
			log.Printf("[thumbnails] unable to inspect ffmpeg filters: %v", m.filterCapsErr)
		}
	})
	if m.filterCaps == nil {
		return map[string]bool{}
	}
	return m.filterCaps
}

func (m *ThumbnailManager) thumbnailToneMapMode(toneMap bool, dvProfile string) thumbnailToneMapMode {
	if !toneMap {
		return thumbnailToneMapNone
	}
	caps := m.ffmpegFilterCaps()
	libplaceboUsable := caps["libplacebo"] && caps[thumbnailLibplaceboRuntime]
	if isDolbyVisionProfile5(dvProfile) {
		if libplaceboUsable {
			return thumbnailToneMapLibplacebo
		}
		return thumbnailToneMapUnsupported
	}
	if caps["zscale"] {
		return thumbnailToneMapZscale
	}
	if libplaceboUsable {
		return thumbnailToneMapLibplacebo
	}
	if caps["tonemap"] {
		return thumbnailToneMapFFmpeg
	}
	return thumbnailToneMapUnsupported
}

func thumbnailFilter(mode thumbnailToneMapMode) string {
	if mode == thumbnailToneMapNone {
		return fmt.Sprintf("scale=%d:-2:flags=lanczos,format=yuvj420p,setparams=color_primaries=bt709:color_trc=bt709:colorspace=bt709:range=full", thumbnailWidth)
	}
	switch mode {
	case thumbnailToneMapLibplacebo:
		return fmt.Sprintf("libplacebo=w=%d:h=-2:tonemapping=bt.2390:colorspace=bt709:color_primaries=bt709:color_trc=bt709:range=tv,format=yuvj420p,setparams=color_primaries=bt709:color_trc=bt709:colorspace=bt709:range=full", thumbnailWidth)
	case thumbnailToneMapZscale:
		return fmt.Sprintf("setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc,zscale=t=linear:npl=100,format=gbrpf32le,tonemap=tonemap=mobius:param=0.35:desat=0:peak=1000,zscale=t=bt709:m=bt709:p=bt709:r=tv,eq=brightness=0.03:contrast=1.08:saturation=1.15:gamma=0.98,scale=%d:-2:flags=lanczos,format=yuvj420p,setparams=color_primaries=bt709:color_trc=bt709:colorspace=bt709:range=full", thumbnailWidth)
	default:
		return fmt.Sprintf("format=gbrpf32le,tonemap=tonemap=mobius:param=0.35:desat=0:peak=1000,eq=brightness=0.18:contrast=1.38:saturation=2.15:gamma=0.85,scale=%d:-2:flags=lanczos,format=yuvj420p,setparams=color_primaries=bt709:color_trc=bt709:colorspace=bt709:range=full", thumbnailWidth)
	}
}

func thumbnailInputUnavailable(output []byte) bool {
	text := strings.ToLower(string(output))
	return strings.Contains(text, "error opening input") ||
		strings.Contains(text, "connection refused") ||
		strings.Contains(text, "operation timed out") ||
		strings.Contains(text, "server returned 4xx") ||
		strings.Contains(text, "server returned 5xx")
}
