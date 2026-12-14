package metadata

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"novastream/models"
)

func (c *tmdbClient) fetchShelfTitles(ctx context.Context, opts TMDBListOptions) ([]models.Title, int, error) {
	if !c.isConfigured() {
		return nil, 0, errors.New("tmdb api key not configured")
	}
	opts.SourceType = normalizeTMDBShelfSourceType(opts.SourceType)
	if _, ok := tmdbShelfSourceTypes[opts.SourceType]; !ok {
		return nil, 0, fmt.Errorf("unsupported tmdb source type %q", opts.SourceType)
	}
	sourceID := parseTMDBSourceID(opts.SourceID)
	if opts.SourceType != TMDBSourceCustomDiscover && sourceID <= 0 {
		return nil, 0, errors.New("tmdb source ID required")
	}
	if opts.Offset < 0 {
		opts.Offset = 0
	}
	unlimited := opts.Limit <= 0
	if unlimited {
		opts.Limit = 0
	} else if opts.Limit > 500 {
		opts.Limit = 500
	}
	rawCapacity := 0
	if !unlimited {
		rawCapacity = opts.Offset + opts.Limit
	}
	mediaTypes := normalizeTMDBShelfMediaTypes(opts.SourceType, opts.MediaType)
	rawItems := make([]tmdbShelfTitle, 0, rawCapacity)
	total := 0

	filters, err := parseTMDBDiscoverQuery(opts.DiscoverQuery)
	if err != nil {
		return nil, 0, err
	}
	switch opts.SourceType {
	case TMDBSourceProductionCompany, TMDBSourceNetwork, TMDBSourceCustomDiscover:
		if opts.SourceType == TMDBSourceProductionCompany {
			addRequiredTMDBFilter(filters, "companies", strconv.FormatInt(sourceID, 10))
		} else if opts.SourceType == TMDBSourceNetwork {
			addRequiredTMDBFilter(filters, "networks", strconv.FormatInt(sourceID, 10))
		}
		needed := opts.Offset + opts.Limit
		for _, mediaType := range mediaTypes {
			typeItems, typeTotal, fetchErr := c.fetchDiscoverShelfTitles(
				ctx,
				mediaType,
				filters,
				opts.Sort,
				needed,
				unlimited,
			)
			if fetchErr != nil {
				return nil, 0, fetchErr
			}
			rawItems = append(rawItems, typeItems...)
			total += typeTotal
		}
	default:
		items, fetchErr := c.staticShelfTitles(ctx, opts, sourceID)
		if fetchErr != nil {
			return nil, 0, fetchErr
		}
		mediaItems := make([]tmdbShelfTitle, 0, len(items))
		for _, item := range items {
			if tmdbShelfTitleMatchesMediaTypes(item, mediaTypes) {
				mediaItems = append(mediaItems, item)
			}
		}
		rawItems, fetchErr = c.filterStaticShelfTitles(ctx, mediaItems, filters)
		if fetchErr != nil {
			return nil, 0, fetchErr
		}
	}

	if opts.SourceType != TMDBSourceProductionCompany &&
		opts.SourceType != TMDBSourceNetwork &&
		opts.SourceType != TMDBSourceCustomDiscover {
		total = len(rawItems)
	}
	sortTMDBShelfTitles(rawItems, opts.Sort)
	seen := make(map[string]struct{}, len(rawItems))
	titleCapacity := len(rawItems)
	if !unlimited {
		titleCapacity = minInt(opts.Limit, titleCapacity)
	}
	titles := make([]models.Title, 0, titleCapacity)
	for _, item := range rawItems {
		forcedMediaType := ""
		if len(mediaTypes) == 1 {
			forcedMediaType = mediaTypes[0]
		}
		title, ok := item.toTitle(forcedMediaType)
		if !ok {
			continue
		}
		if _, exists := seen[title.ID]; exists {
			continue
		}
		seen[title.ID] = struct{}{}
		if len(seen) <= opts.Offset {
			continue
		}
		titles = append(titles, title)
		if !unlimited && len(titles) == opts.Limit {
			break
		}
	}
	return titles, total, nil
}

func tmdbOriginalLanguageFilter(lang string) string {
	normalized := normalizeLanguage(lang)
	if len(normalized) < 2 {
		return ""
	}
	return strings.ToLower(normalized[:2])
}

func tmdbOriginalLanguageMatches(value, want string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	want = strings.ToLower(strings.TrimSpace(want))
	return value != "" && want != "" && value == want
}

// isUnratedCertification reports placeholder certifications that carry no rating.
func isUnratedCertification(cert string) bool {
	switch strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(cert), "-", "")) {
	case "NR", "UR", "UNRATED", "NOTRATED":
		return true
	}
	return false
}
