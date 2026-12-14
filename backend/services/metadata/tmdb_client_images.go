package metadata

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"

	"novastream/models"
)

func (c *tmdbClient) fetchImagesWithAnalysis(ctx context.Context, mediaType string, tmdbID int64, analyze bool) (*tmdbImagesResult, error) {
	if !c.isConfigured() {
		return nil, errors.New("tmdb api key not configured")
	}

	// Map "series" to "tv" for TMDB API
	apiMediaType := strings.ToLower(strings.TrimSpace(mediaType))
	if apiMediaType != "movie" {
		apiMediaType = "tv"
	}

	endpoint, err := url.JoinPath(tmdbBaseURL, apiMediaType, fmt.Sprintf("%d", tmdbID), "images")
	if err != nil {
		return nil, err
	}
	// Don't filter logos server-side — TMDB's include_image_language returns 0 results
	// for many shows. Fetch all logos then filter client-side by language preference.
	preferredLang := c.logoLanguage()
	endpoint = endpoint + "?api_key=" + c.apiKey

	var payload tmdbImagesResponse
	if err := c.doGET(ctx, endpoint, &payload); err != nil {
		return nil, fmt.Errorf("tmdb images for %s/%d failed: %w", apiMediaType, tmdbID, err)
	}

	result := &tmdbImagesResult{LogoSelectionVersion: 1}

	// Find best logo: prefer user's language, then English, then no-language.
	// If none exists, use the best available logo rather than leaving the hero
	// without any artwork. It may be translated, so mark it as a fallback.
	// Logo selection and brightness both download images, so they run
	// alongside the backdrop ranking below.
	var logoWG sync.WaitGroup
	var logo *models.Image
	if len(payload.Logos) > 0 {
		correctKnownLogoLanguages(apiMediaType, tmdbID, payload.Logos)
		logoWG.Add(1)
		go func() {
			defer logoWG.Done()
			selectedLogo, ok := c.selectLogoCandidate(ctx, payload.Logos, preferredLang)
			if !ok {
				return
			}
			logo = buildTMDBImage(selectedLogo.FilePath, tmdbLogoSize, "logo")
			if logo != nil {
				logo.Width = selectedLogo.Width
				logo.Height = selectedLogo.Height
				logo.Language = selectedLogo.ISO6391
				logo.IsFallbackLanguage = selectedLogo.ISO6391 != preferredLang
				if analyze {
					logo.IsDark = c.isImageDark(ctx, logo.URL)
				}
			}
		}()
	}

	if len(payload.Backdrops) > 0 {
		var textless []tmdbImageItem
		var withText []tmdbImageItem
		for _, b := range payload.Backdrops {
			if b.ISO6391 == "" {
				textless = append(textless, b)
			} else if b.ISO6391 == preferredLang || b.ISO6391 == "en" {
				withText = append(withText, b)
			}
		}
		if len(textless) > 0 {
			sort.Slice(textless, func(i, j int) bool {
				return textless[i].VoteAverage > textless[j].VoteAverage
			})
			result.TextlessBackdrop = buildTMDBImage(textless[0].FilePath, tmdbBackdropSize, "backdrop")
			if result.TextlessBackdrop != nil {
				result.TextlessBackdrop.IsTextless = true
			}
		}
		if len(withText) > 0 {
			sort.Slice(withText, func(i, j int) bool {
				if preferredLang != "" && preferredLang != "en" {
					iPref := withText[i].ISO6391 == preferredLang
					jPref := withText[j].ISO6391 == preferredLang
					if iPref != jPref {
						return iPref
					}
				}
				iEng := withText[i].ISO6391 == "en"
				jEng := withText[j].ISO6391 == "en"
				if iEng != jEng {
					return iEng
				}
				return withText[i].VoteAverage > withText[j].VoteAverage
			})
			result.TextBackdrop = buildTMDBImage(withText[0].FilePath, tmdbBackdropSize, "backdrop")
			if result.TextBackdrop != nil {
				result.TextBackdrop.Language = withText[0].ISO6391
				result.TextBackdrop.IsFallbackLanguage = withText[0].ISO6391 != preferredLang
			}
		}
		result.Backdrops = c.rankAlternateBackdropsWithAnalysis(ctx, textless, result.TextlessBackdrop, result.TextBackdrop, analyze)
	}

	// Find best textless poster (no language = textless) and best text poster (has language tag)
	if len(payload.Posters) > 0 {
		var textless []tmdbImageItem
		var withText []tmdbImageItem
		for _, p := range payload.Posters {
			if p.ISO6391 == "" {
				textless = append(textless, p)
			} else if p.ISO6391 == preferredLang || p.ISO6391 == "en" {
				withText = append(withText, p)
			}
		}
		if len(textless) > 0 {
			// Sort by vote average (highest first)
			sort.Slice(textless, func(i, j int) bool {
				return textless[i].VoteAverage > textless[j].VoteAverage
			})
			result.TextlessPoster = buildTMDBImage(textless[0].FilePath, tmdbPosterSize, "poster")
			if result.TextlessPoster != nil {
				result.TextlessPoster.IsTextless = true
			}
		}
		if len(withText) > 0 {
			// Prefer user's language, then English, then highest vote average
			sort.Slice(withText, func(i, j int) bool {
				if preferredLang != "" && preferredLang != "en" {
					iPref := withText[i].ISO6391 == preferredLang
					jPref := withText[j].ISO6391 == preferredLang
					if iPref != jPref {
						return iPref
					}
				}
				iEng := withText[i].ISO6391 == "en"
				jEng := withText[j].ISO6391 == "en"
				if iEng != jEng {
					return iEng
				}
				return withText[i].VoteAverage > withText[j].VoteAverage
			})
			result.TextPoster = buildTMDBImage(withText[0].FilePath, tmdbPosterSize, "poster")
			if result.TextPoster != nil {
				result.TextPoster.Language = withText[0].ISO6391
				result.TextPoster.IsFallbackLanguage = withText[0].ISO6391 != preferredLang
			}
		}
		result.Posters = rankAlternatePosters(payload.Posters, result.TextlessPoster, preferredLang)
	}

	logoWG.Wait()
	result.Logo = logo
	return result, nil
}

// TMDB currently labels this English One Last Shot wordmark as Esperanto.
// Keep the correction tied to the image path so this wordmark wins over
// translated logos when there is no correctly tagged English candidate.
func correctKnownLogoLanguages(mediaType string, tmdbID int64, logos []tmdbImageItem) {
	if mediaType != "movie" || tmdbID != 1607127 {
		return
	}
	for i := range logos {
		if logos[i].FilePath == "/3cVzXee30ZNDuWvB7r96OmfT3sO.png" && logos[i].ISO6391 == "eo" {
			logos[i].ISO6391 = "en"
		}
	}
}

func rankAlternatePosters(items []tmdbImageItem, primary *models.Image, preferredLang string) []models.Image {
	const maxAlternatePosters = 7
	primaryKey := ""
	if primary != nil {
		primaryKey = comparableTMDBImageURL(primary.URL)
	}

	usable := make([]tmdbImageItem, 0, len(items))
	for _, item := range items {
		if logoLanguageRank(item, preferredLang) >= 0 {
			usable = append(usable, item)
		}
	}
	sort.SliceStable(usable, func(i, j int) bool {
		iRank := logoLanguageRank(usable[i], preferredLang)
		jRank := logoLanguageRank(usable[j], preferredLang)
		if iRank != jRank {
			return iRank < jRank
		}
		return usable[i].VoteAverage > usable[j].VoteAverage
	})
	seen := make(map[string]struct{})
	result := make([]models.Image, 0, maxAlternatePosters)
	for _, item := range usable {
		img := buildTMDBImage(item.FilePath, tmdbPosterSize, "poster")
		if img == nil {
			continue
		}
		key := comparableTMDBImageURL(img.URL)
		if key == "" || key == primaryKey {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		img.Language = item.ISO6391
		img.IsTextless = item.ISO6391 == ""
		img.IsFallbackLanguage = item.ISO6391 != "" && item.ISO6391 != preferredLang
		result = append(result, *img)
		if len(result) == maxAlternatePosters {
			break
		}
	}
	return result
}

func (c *tmdbClient) selectLogoCandidate(ctx context.Context, logos []tmdbImageItem, preferredLang string) (tmdbImageItem, bool) {
	return selectLogoCandidate(logos, preferredLang, func(item tmdbImageItem) bool {
		return c.isWhiteOnlySVGLogo(ctx, item)
	})
}

func selectLogoCandidate(logos []tmdbImageItem, preferredLang string, isWhiteOnly func(tmdbImageItem) bool) (tmdbImageItem, bool) {
	var usable []tmdbImageItem
	for _, l := range logos {
		if logoLanguageRank(l, preferredLang) >= 0 {
			usable = append(usable, l)
		}
	}
	if len(usable) == 0 {
		usable = append(usable, logos...)
	}
	if len(usable) == 0 {
		return tmdbImageItem{}, false
	}

	sort.Slice(usable, func(i, j int) bool {
		li, lj := usable[i], usable[j]
		iRank := logoLanguageRank(li, preferredLang)
		jRank := logoLanguageRank(lj, preferredLang)
		if iRank != jRank {
			return iRank < jRank
		}
		return li.VoteAverage > lj.VoteAverage
	})

	selected := usable[0]
	if !isWhiteOnly(selected) {
		return selected, true
	}

	selectedRank := logoLanguageRank(selected, preferredLang)
	for _, candidate := range usable[1:] {
		if logoLanguageRank(candidate, preferredLang) != selectedRank {
			break
		}
		if !isWhiteOnly(candidate) {
			log.Printf("[metadata] logo selection: skipped white-only svg %s in favor of %s", selected.FilePath, candidate.FilePath)
			return candidate, true
		}
	}

	return selected, true
}

func logoLanguageRank(item tmdbImageItem, preferredLang string) int {
	if preferredLang != "" && preferredLang != "en" && item.ISO6391 == preferredLang {
		return 0
	}
	if item.ISO6391 == "en" {
		return 1
	}
	if item.ISO6391 == "" {
		return 2
	}
	return -1
}

func (c *tmdbClient) isWhiteOnlySVGLogo(ctx context.Context, item tmdbImageItem) bool {
	if !strings.HasSuffix(strings.ToLower(item.FilePath), ".svg") {
		return false
	}
	img := buildTMDBImage(item.FilePath, tmdbLogoSize, "logo")
	if img == nil {
		return false
	}
	return c.isWhiteOnlySVGURL(ctx, img.URL)
}

func (c *tmdbClient) isWhiteOnlySVGURL(ctx context.Context, imageURL string) bool {
	if !strings.HasSuffix(strings.ToLower(strings.Split(imageURL, "?")[0]), ".svg") {
		return false
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, imageURL, nil)
	if err != nil {
		log.Printf("[metadata] logo svg color: failed to create request: %v", err)
		return false
	}

	resp, err := doRedacted(c.httpc, req)
	if err != nil {
		log.Printf("[metadata] logo svg color: fetch failed: %v", err)
		return false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		log.Printf("[metadata] logo svg color: fetch returned %d", resp.StatusCode)
		return false
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		log.Printf("[metadata] logo svg color: read failed: %v", err)
		return false
	}
	return isWhiteOnlySVGXML(string(body))
}

func isWhiteOnlySVGXML(svg string) bool {
	fillMatches := regexp.MustCompile(`(?i)\bfill\s*[:=]\s*["']?\s*(#[0-9a-f]{3,8}|white|rgb\(\s*255\s*,\s*255\s*,\s*255\s*\))`).FindAllStringSubmatch(svg, -1)
	if len(fillMatches) == 0 {
		return false
	}

	hasWhiteFill := false
	for _, match := range fillMatches {
		if len(match) < 2 {
			continue
		}
		color := strings.ToLower(strings.TrimSpace(match[1]))
		if color == "#fff" || color == "#ffffff" || color == "#ffffffff" || color == "white" || strings.HasPrefix(color, "rgb(") {
			hasWhiteFill = true
			continue
		}
		if color != "none" {
			return false
		}
	}
	return hasWhiteFill
}

type backdropVisualSignature struct {
	dHash uint64
	rgb   []float64
	gray  []float64
	edge  []float64
	crops []backdropCropSignature
}

type backdropCropSignature struct {
	rgb  []float64
	gray []float64
	edge []float64
	hist []float64
}

type rankedBackdropCandidate struct {
	image *models.Image
	score float64
}

func (c *tmdbClient) rankAlternateBackdrops(ctx context.Context, items []tmdbImageItem, primary, textBackdrop *models.Image) []models.Image {
	return c.rankAlternateBackdropsWithAnalysis(ctx, items, primary, textBackdrop, true)
}
