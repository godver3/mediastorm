package handlers

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"novastream/models"
	"novastream/services/localmedia"
	"novastream/services/playback"
)

// nzbResolveTimeout bounds making a library's NZB file streamable: an external
// engine may never finish it.
var nzbResolveTimeout = 3 * time.Minute

// NZBFileResolver makes the release of an NZB file streamable
// (playback.Service).
type NZBFileResolver interface {
	ResolveNZBFile(ctx context.Context, candidate models.NZBResult, fileName string, nzbBytes []byte) (*models.PlaybackResolution, error)
}

// errNZBNotPlayable is what a client learns; the log has the reason.
var errNZBNotPlayable = fmt.Errorf("%w: the release of this NZB file cannot be streamed", localmedia.ErrLocalMediaNotPlayable)

// SetNZBFiles lets NZB files in the libraries play; prober checks what they
// stream.
func (h *LocalMediaHandler) SetNZBFiles(resolver NZBFileResolver, prober VideoFullProber) {
	h.nzbResolver, h.nzbProber = resolver, prober
}

// resolveNZBItem makes the release of a library's NZB file streamable for a
// profile: of a release with several episodes, the one asked for, else the
// item's own.
func (h *LocalMediaHandler) resolveNZBItem(ctx context.Context, profileID string, item models.LocalMediaItem, asked LibraryCopyQuery) (*models.PlaybackResolution, error) {
	if h.nzbResolver == nil {
		return nil, errNZBNotPlayable
	}
	data, err := localmedia.ReadNZBFile(item.FilePath)
	if errors.Is(err, localmedia.ErrItemNotFound) {
		return nil, err
	}
	if err != nil {
		log.Printf("[localmedia] NZB item=%s: %v", item.ID, err)
		return nil, errNZBNotPlayable
	}
	ctx, cancel := context.WithTimeout(ctx, nzbResolveTimeout)
	defer cancel()
	resolve := func(episode int) (*models.PlaybackResolution, error) {
		candidate := models.NZBResult{
			Title:       localmedia.NZBReleaseName(item.FilePath),
			ServiceType: models.ServiceTypeUsenet,
			SizeBytes:   item.SizeBytes,
			Attributes:  map[string]string{},
		}
		// An item numbered through its series ("Show - 1071") has no season:
		// its release name says which episode it is.
		if item.LibraryType == models.LocalMediaLibraryTypeShow && item.SeasonNumber > 0 && episode > 0 {
			candidate.Attributes["targetSeason"] = strconv.Itoa(item.SeasonNumber)
			candidate.Attributes["targetEpisode"] = strconv.Itoa(episode)
			candidate.Attributes["targetEpisodeCode"] = fmt.Sprintf("S%02dE%02d", item.SeasonNumber, episode)
			if asked.Absolute > 0 {
				candidate.Attributes["absoluteEpisodeNumber"] = strconv.Itoa(asked.Absolute)
			}
		}
		annotateResultProfile(&candidate, profileID)
		return h.nzbResolver.ResolveNZBFile(ctx, candidate, filepath.Base(item.FilePath), data)
	}
	episode := item.EpisodeNumber
	if asked.Season == item.SeasonNumber && asked.Episode > 0 {
		episode = asked.Episode
	}
	resolution, err := resolve(episode)
	if episode != item.EpisodeNumber && errors.Is(err, playback.ErrEpisodeNotInRelease) {
		resolution, err = resolve(item.EpisodeNumber) // one file holds both
	}
	if err == nil && (resolution == nil || strings.TrimSpace(resolution.WebDAVPath) == "") {
		err = errors.New("resolved to no stream")
	}
	if err != nil {
		log.Printf("[localmedia] NZB item=%s file=%q does not resolve: %v", item.ID, item.FilePath, err)
		return nil, errNZBNotPlayable
	}
	return resolution, nil
}

// probeNZBRelease checks that a resolved release holds video that plays, as
// for a searched one. Without a prober the result is nil.
func probeNZBRelease(ctx context.Context, prober VideoFullProber, resolution *models.PlaybackResolution) (*VideoFullResult, error) {
	if isM2TSStreamPath(resolution.WebDAVPath) {
		return nil, errors.New("unsupported .m2ts stream")
	}
	if prober == nil && resolution.Probe == nil {
		return nil, nil
	}
	probe, err := probeResolvedCandidate(ctx, prober, resolution)
	if err != nil {
		return nil, err
	}
	return probe, validatePrequeueVideoProbe(probe)
}

// playbackSource is the path a library item streams from, with its probe: for
// an NZB file, those of its release.
func (h *LocalMediaHandler) playbackSource(ctx context.Context, profileID string, item *models.LocalMediaItem) (string, *models.LocalMediaProbe, error) {
	if !localmedia.IsNZBFile(item.FilePath) {
		probe, err := h.service.ProbeItemForPlayback(ctx, item)
		if err != nil {
			return "", nil, err
		}
		return localmedia.BuildStreamPath(*item), probe, nil
	}
	resolution, err := h.resolveNZBItem(ctx, profileID, *item, LibraryCopyQuery{})
	if err != nil {
		return "", nil, err
	}
	full, err := probeNZBRelease(ctx, h.nzbProber, resolution)
	if err != nil {
		log.Printf("[localmedia] NZB item=%s file=%q holds no playable video: %v", item.ID, item.FilePath, err)
		return "", nil, errNZBNotPlayable
	}
	probe := &models.LocalMediaProbe{SizeBytes: item.SizeBytes}
	if full != nil {
		probe.VideoCodec, probe.Width, probe.Height, probe.DurationSeconds = full.VideoCodec, full.VideoWidth, full.VideoHeight, full.Duration
	}
	return resolution.WebDAVPath, probe, nil
}

// writePlaybackSourceError answers a library item that cannot be played.
func writePlaybackSourceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, localmedia.ErrLocalMediaNotPlayable):
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
	case errors.Is(err, localmedia.ErrItemNotFound), errors.Is(err, localmedia.ErrLibraryNotFound):
		http.Error(w, "local media item not found", http.StatusNotFound)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// libraryCopyVersion names a library file and its state.
func libraryCopyVersion(item models.LocalMediaItem) string {
	modified := int64(0)
	if item.ModifiedAt != nil {
		modified = item.ModifiedAt.UnixNano()
	}
	return fmt.Sprintf("%s|%d|%d", item.ID, item.SizeBytes, modified)
}

// resolveLibraryCopy is what a library copy streams: a file as it is, an NZB
// file its release, once that is found to play.
func (h *PrequeueHandler) resolveLibraryCopy(ctx context.Context, prequeueID, mediaType string, episode *models.EpisodeReference, copy *LibraryCopy) (prequeueResolutionChoice, error) {
	if copy.Resolve == nil {
		return prequeueResolutionChoice{resolution: &models.PlaybackResolution{WebDAVPath: copy.StreamPath, FileSize: copy.SizeBytes}}, nil
	}
	h.store.UpdateWorker(prequeueID, func(e *playback.PrequeueEntry) { e.Status = playback.PrequeueStatusResolving })
	resolution, err := copy.Resolve(ctx)
	if err != nil {
		return prequeueResolutionChoice{}, err
	}
	probe, err := probeNZBRelease(ctx, h.fullProber, resolution)
	if err != nil {
		return prequeueResolutionChoice{}, err
	}
	if probe != nil {
		if err := validatePrequeueDuration(mediaType, episode, 0, probe.Duration); err != nil {
			return prequeueResolutionChoice{}, err
		}
	}
	// The library knows the release's size; an NZB's largest file, which a
	// resolve reports, may be one volume of an archive.
	resolved := *resolution
	resolved.FileSize = max(resolved.FileSize, copy.SizeBytes)
	return prequeueResolutionChoice{resolution: &resolved, probeResult: probe}, nil
}
