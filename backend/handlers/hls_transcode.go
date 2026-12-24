package handlers

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os/exec"
	"path/filepath"
	"time"

	"novastream/services/streaming"
)

// startTranscoding begins FFmpeg HLS transcoding
func (m *HLSManager) startTranscoding(ctx context.Context, session *HLSSession, forceAAC bool) error {
	tr := &transcodeRun{m: m, ctx: ctx, session: session, forceAAC: forceAAC}
	if tr.prepareInput() {
		return tr.ret0
	}
	// where the pipe input starts in the file
	if !tr.hasDirectURL {
		// Fall back to pipe streaming only if direct URL not available
		providerStartTime := time.Now()
		log.Printf("[hls] session %s: requesting stream from provider", tr.session.ID)

		// Calculate byte offset from time offset for seeking support
		var rangeHeader string
		if tr.session.TranscodingOffset > 0 && tr.session.Duration > 0 {
			// Get file size for byte offset calculation
			headResp, err := tr.m.streamer.Stream(tr.ctx, streaming.Request{
				Path:   tr.session.Path,
				Method: http.MethodHead,
			})
			if err == nil && headResp != nil {
				fileSize := headResp.ContentLength
				headResp.Close()

				if fileSize > 0 {
					// Calculate approximate byte offset: (fileSize / duration) * transcodingOffset
					byteOffset := int64(float64(fileSize) / tr.session.Duration * tr.session.TranscodingOffset)

					if byteOffset > 0 && supportsPipeRange(tr.session.Path) {
						if isMatroskaPath(tr.session.Path) {
							if byteOffset <= matroskaHeaderPrefixBytes {
								log.Printf("[hls] session %s: matroska offset %d too small for ranged pipe; streaming from start", tr.session.ID, byteOffset)
								byteOffset = 0
								tr.headerPrefix = nil
								tr.requireMatroskaAlign = false
							} else {
								headerLen := matroskaHeaderPrefixBytes
								if headerLen > byteOffset {
									headerLen = byteOffset
								}

								if prefix, err := tr.m.fetchHeaderPrefix(tr.ctx, tr.session.Path, headerLen); err != nil {
									log.Printf("[hls] session %s: failed to fetch matroska header prefix: %v (falling back to full stream)", tr.session.ID, err)
									byteOffset = 0
									tr.headerPrefix = nil
									tr.requireMatroskaAlign = false
								} else if len(prefix) == 0 {
									log.Printf("[hls] session %s: matroska header prefix empty, disabling ranged pipe", tr.session.ID)
									byteOffset = 0
									tr.headerPrefix = nil
									tr.requireMatroskaAlign = false
								} else {
									tr.headerPrefix = prefix
									tr.requireMatroskaAlign = true
									log.Printf("[hls] session %s: prefetched %d bytes of matroska header for ranged seek", tr.session.ID, len(prefix))

									if byteOffset > matroskaSeekBackoffBytes {
										byteOffset -= matroskaSeekBackoffBytes
										log.Printf("[hls] session %s: backing off %d bytes to help align matroska cluster (transcodingOffset=%.3fs)",
											tr.session.ID, matroskaSeekBackoffBytes, tr.session.TranscodingOffset)
									} else {
										log.Printf("[hls] session %s: matroska offset %d smaller than backoff; streaming from start", tr.session.ID, byteOffset)
										byteOffset = 0
										tr.headerPrefix = nil
										tr.requireMatroskaAlign = false
									}
								}
							}
						}

						if byteOffset > 0 {
							rangeHeader = fmt.Sprintf("bytes=%d-", byteOffset)
							tr.pipeOffset = byteOffset
							log.Printf("[hls] session %s: seeking pipe input from byte %d (time %.3fs, fileSize %d, duration %.3fs)",
								tr.session.ID, byteOffset, tr.session.TranscodingOffset, fileSize, tr.session.Duration)
						}
					} else if byteOffset > 0 {
						log.Printf("[hls] session %s: container %q does not support ranged pipe seeks; streaming from start", tr.session.ID, filepath.Ext(tr.session.Path))
					}
				}
			}
		}

		streamResp, err := tr.m.streamer.Stream(tr.ctx, streaming.Request{
			Path:        tr.session.Path,
			Method:      http.MethodGet,
			RangeHeader: rangeHeader,
		})
		if err != nil {
			log.Printf("[hls] session %s: provider stream failed after %v: %v",
				tr.session.ID, time.Since(providerStartTime), err)
			tr.m.sourceMonitor(tr.session).readFailed(err)
			return fmt.Errorf("provider stream: %w", err)
		}
		if err := tr.checkPipeResponse(streamResp); err != nil {
			_ = streamResp.Close()
			return fmt.Errorf("provider stream: %w", err)
		}
		tr.pipe = newPipeSource(tr, streamResp, tr.pipeOffset)
		defer tr.pipe.Close()
		tr.usingPipe = true

		log.Printf("[hls] session %s: provider stream established in %v", tr.session.ID, time.Since(providerStartTime))
	}
	tr.buildBaseArgs()
	tr.buildVideoArgs()
	if tr.buildSubtitleAndOutputArgs() {
		return tr.ret0
	}
	tr.startFFmpegAndMonitors()
	if tr.superviseFFmpeg() {
		return tr.ret0
	}
	if tr.handleFFmpegExit() {
		return tr.ret0
	}
	return tr.ret0
}

// transcodeRun carries what the phases of startTranscoding share.
type transcodeRun struct {
	m                                     *HLSManager
	ctx                                   context.Context
	session                               *HLSSession
	forceAAC                              bool
	startTime                             time.Time
	stableCastMode                        bool
	stableCopyMode                        bool
	audioStreams                          []audioStreamInfo
	subtitleStreams                       []subtitleStreamInfo
	hasTrueHD                             bool
	hasCompatibleAudio                    bool
	hasDirectURL                          bool
	pipe                                  *pipeSource
	usingPipe                             bool
	headerPrefix                          []byte
	requireMatroskaAlign                  bool
	proxyURL                              string
	directInputPath                       string
	proxy                                 *throttlingProxy
	followInput                           bool
	growingSkip                           int64
	growingStart                          float64
	pipeOffset                            int64
	playlistPath                          string
	segmentPattern                        string
	args                                  []string
	forceVideoTranscodeForWebSubtitleSeek bool
	webEncodePlan                         videoEncodePlan
	useWebEncodePlan                      bool
	castSegmentStartNumber                int
	mappedSpecificAudio                   bool
	webSubtitleRendition                  bool
	webSubtitleAbsIndex                   int
	needsVideoTranscode                   bool
	videoCodec                            string
	segmentExt                            string
	needsFmp4                             bool
	castPlanAudioCodec                    string
	castPlanAudioChannels                 int
	audioCopied                           bool
	cmd                                   *exec.Cmd
	stderr                                io.ReadCloser
	err                                   error
	dvErrorCh                             chan struct{}
	dvErrorDetected                       bool
	hdrMetadataErrorCh                    chan struct{}
	hdrMetadataErrorDetected              bool
	inputErrorDetected                    bool
	perfDone                              chan struct{}
	idleTimeout                           time.Duration
	idleDone                              chan struct{}
	completionTime                        time.Duration
	hdrMetadataWasDisabled                bool
	ret0                                  error

	// burn is the picture subtitle drawn into the video, decided with the
	// input (the -map of the video) and drawn with the video arguments.
	burn burnPlan
}
