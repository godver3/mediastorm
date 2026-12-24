package importer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"novastream/internal/mediaresolve"
	"novastream/internal/usenet"
	"novastream/internal/usenetpool"
)

// sideArchiveRatio is how many times larger than an archive the release's video
// has to be for the archive to be an extra, such as subtitles.
const sideArchiveRatio = 4

// sameEpisodeRatio is the same for an archive named like the episode that is
// there. It still has to be smaller, as it could be one half of the episode.
const sameEpisodeRatio = 2

// importedVideo is a playable video of a release, with its path inside the
// folder of the import.
type importedVideo struct {
	path string
	size int64
}

// weighLostArchives decides what the loss of some archives means for a release.
// In a pack the other episodes stay of use: partial is then true, and what is
// left must not be taken for the whole release. An extra is not missed at all.
// Anything else, such as one of two discs of a movie, makes the release
// unusable, because the video that is left would play in place of the lost one.
func weighLostArchives(lost []archiveFailure, videos []importedVideo) (partial bool, err error) {
	if len(lost) == 0 {
		return false, nil
	}
	episodes := map[string]bool{}
	var largest int64
	for _, video := range videos {
		episodes[packEpisode(video.path)] = true
		largest = max(largest, video.size)
	}
	main := largestFailure(lost)
	ratio := int64(sideArchiveRatio)
	if label := packEpisode(main.name); label != "" && episodes[label] {
		ratio = sameEpisodeRatio
	}
	for _, archive := range lost {
		episodes[packEpisode(archive.name)] = true
	}
	delete(episodes, "") // no episode in the name
	if len(videos) > 0 && len(episodes) > 1 {
		return true, nil
	}
	if main.size*ratio >= largest {
		return false, main.err
	}
	return false, nil
}

// discNumberRE matches names whose number may be that of a disc: "Movie.CD-01",
// and "Movie-01", which could as well be an episode.
var discNumberRE = regexp.MustCompile(`(?i)(?:^|[^a-z])(?:cd|dvd|dis[ck])[ ._-]*\d|[^ ]-\d{1,2}(?:[/\\]|$)`)

// packEpisode returns the episode named in a path, or "" if there is none or it
// may be the part of a movie instead.
func packEpisode(name string) string {
	label := mediaresolve.EpisodeLabel(name)
	if strings.HasPrefix(label, "e") && discNumberRE.MatchString(name) { // a number alone
		return ""
	}
	return label
}

// nestedFailures returns what is lost because the archives inside the files of
// the archive named set could not be read, or not all of them.
func nestedFailures(set string, files []rarContent, err error) []archiveFailure {
	var broken *brokenArchivesError
	if errors.As(err, &broken) {
		failures := slices.Clone(broken.failures)
		for i := range failures {
			failures[i].name = filepath.Join(set, failures[i].name)
		}
		return failures
	}
	if set == "" {
		return nil
	}
	failure := archiveFailure{name: set, err: err}
	for _, file := range files {
		failure.size += file.Size
	}
	return []archiveFailure{failure}
}

var sampleArchiveRE = regexp.MustCompile(`(?i)(?:^samples?-|(?:^|[^a-z0-9])samples?$)`)

// isSampleArchive reports whether an archive is named as the sample of a
// release. The video in it often is not.
func isSampleArchive(name string) bool { return sampleArchiveRE.MatchString(name) }

// errMayPass marks the failure of an archive whose articles could not be read
// for a reason that says nothing about the articles, such as a lost connection.
var errMayPass = errors.New("articles could not be read for now")

// mayPass reports whether another import may find one of the archives intact.
func mayPass(failures []archiveFailure) bool {
	return slices.ContainsFunc(failures, func(f archiveFailure) bool {
		return errors.Is(f.err, errMayPass) ||
			errors.Is(f.err, usenetpool.ErrProviderUnavailable) ||
			errors.Is(f.err, context.DeadlineExceeded)
	})
}

// mayLackArchives reports whether the volumes of a release may not have been
// told apart, because the name of a file could not be read for now. A volume
// under a random name may then even have been taken for something else.
func mayLackArchives(files []ParsedFile) bool {
	var archive, unnamed bool
	for _, file := range files {
		archive = archive || file.IsRarArchive || file.Is7zArchive
		unnamed = unnamed || file.unnamed
	}
	return archive && unnamed
}

// isArticleGone reports whether an article could not be read because no
// provider has it, or has it without yEnc content.
func isArticleGone(err error) bool {
	if errors.Is(err, usenetpool.ErrProviderUnavailable) {
		return false
	}
	var notFound *usenet.ArticleNotFoundError
	return IsArticleUnavailable(err) ||
		errors.Is(err, usenetpool.ErrArticleNotFoundInProviders) ||
		errors.Is(err, usenetpool.ErrArticleEmpty) ||
		errors.Is(err, usenetpool.ErrNoYencHeaders) ||
		errors.As(err, &notFound)
}

// fetchTracker remembers that reading articles failed for a reason that may
// pass. The archive decoders do not reliably pass such an error on.
type fetchTracker struct {
	mu     sync.Mutex
	failed bool
}

type fetchTrackerKey struct{}

// trackFetches runs read and marks its error with errMayPass if articles could
// not be read for a reason that may pass.
func trackFetches[T any](ctx context.Context, read func(context.Context) (T, error)) (T, error) {
	tracker := &fetchTracker{}
	result, err := read(context.WithValue(ctx, fetchTrackerKey{}, tracker))
	if err == nil || ctx.Err() != nil || isArticleGone(err) {
		return result, err
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if tracker.failed {
		err = fmt.Errorf("%w: %w", err, errMayPass)
	}
	return result, err
}

// noteFetchError tells the tracker in ctx, if any, that reading articles failed.
func noteFetchError(ctx context.Context, err error) {
	if err == nil || ctx.Err() != nil || isArticleGone(err) ||
		errors.Is(err, context.Canceled) || errors.Is(err, io.ErrClosedPipe) { // the reader had enough
		return
	}
	if tracker, ok := ctx.Value(fetchTrackerKey{}).(*fetchTracker); ok {
		tracker.mu.Lock()
		tracker.failed = true
		tracker.mu.Unlock()
	}
}

// trackedPool reports failed article reads to the tracker in ctx. The reader
// built on a pool takes some of them, such as a dropped connection, for the end
// of the article.
type trackedPool struct {
	usenetpool.Pool
	ctx context.Context
}

func (p trackedPool) Body(ctx context.Context, msgID string, w io.Writer, groups []string) (int64, error) {
	n, err := p.Pool.Body(ctx, msgID, w, groups)
	noteFetchError(p.ctx, err)
	return n, err
}
