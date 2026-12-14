package indexer

import (
	"log"
	"sort"
	"strings"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/debrid"
)

// getEffectiveFilterSettings returns the filtering settings to use for a search.
// Settings cascade: Global -> Profile -> Client (client settings win)
func (s *Service) getEffectiveFilterSettings(userID, clientID string, throughput *models.AdaptiveThroughputContext, globalSettings config.Settings) (models.FilterSettings, models.AnimeFilteringSettings, effectiveOverrides) {
	// Start with global settings (as pointers)
	filterSettings := models.FilterSettings{
		MaxSizeMovieGB:                         models.FloatPtr(globalSettings.Filtering.MaxSizeMovieGB),
		MaxSizeEpisodeGB:                       models.FloatPtr(globalSettings.Filtering.MaxSizeEpisodeGB),
		MaxResolution:                          models.StringPtr(globalSettings.Filtering.MaxResolution),
		HDRDVPolicy:                            models.HDRDVPolicy(globalSettings.Filtering.HDRDVPolicy),
		RequiredTerms:                          globalSettings.Filtering.RequiredTerms,
		FilterOutTerms:                         globalSettings.Filtering.FilterOutTerms,
		PreferredTerms:                         globalSettings.Filtering.PreferredTerms,
		NonPreferredTerms:                      globalSettings.Filtering.NonPreferredTerms,
		DownloadPreferredTerms:                 globalSettings.Filtering.DownloadPreferredTerms,
		PreferredScraper:                       models.StringPtr(globalSettings.Filtering.PreferredScraper),
		ServicePriority:                        models.StringPtr(string(globalSettings.Filtering.ServicePriority)),
		UnknownTrackPolicy:                     string(globalSettings.Filtering.UnknownTrackPolicy),
		AdaptivePlaybackEnabled:                models.BoolPtr(globalSettings.Filtering.AdaptivePlaybackEnabled),
		AdaptiveTargetBufferFactor:             models.FloatPtr(globalSettings.Filtering.AdaptiveTargetBufferFactor),
		RealDebridRestrictedTermsFilterEnabled: models.BoolPtr(globalSettings.Filtering.RealDebridRestrictedTermsFilterEnabled),
	}
	overrides := effectiveOverrides{
		BypassFilteringForAIOStreamsOnly: models.BoolPtr(globalSettings.Display.BypassFilteringForAIOStreamsOnly),
		MaxResultsPerResolution:          models.IntPtr(globalSettings.Playback.MaxResultsPerResolution),
	}
	animeSettings := models.AnimeFilteringSettings{
		AnimeLanguageEnabled:   models.BoolPtr(globalSettings.AnimeFiltering.AnimeLanguageEnabled),
		AnimePreferredLanguage: models.StringPtr(globalSettings.AnimeFiltering.AnimePreferredLanguage),
	}

	// Layer 2: Profile settings override global (field-by-field, only if set)
	if userID != "" && s.userSettings != nil {
		userSettings, err := s.userSettings.Get(userID)
		if err != nil {
			log.Printf("[indexer] failed to get user settings for %s: %v", userID, err)
		} else if userSettings != nil {
			log.Printf("[indexer] using per-user filtering settings for user %s", userID)
			profileFiltering := userSettings.Filtering
			if profileFiltering.MaxSizeMovieGB != nil {
				filterSettings.MaxSizeMovieGB = profileFiltering.MaxSizeMovieGB
			}
			if profileFiltering.MaxSizeEpisodeGB != nil {
				filterSettings.MaxSizeEpisodeGB = profileFiltering.MaxSizeEpisodeGB
			}
			if profileFiltering.MaxResolution != nil {
				filterSettings.MaxResolution = profileFiltering.MaxResolution
			}
			if profileFiltering.HDRDVPolicy != "" {
				filterSettings.HDRDVPolicy = profileFiltering.HDRDVPolicy
			}
			if profileFiltering.RequiredTerms != nil {
				filterSettings.RequiredTerms = profileFiltering.RequiredTerms
			}
			if profileFiltering.FilterOutTerms != nil {
				filterSettings.FilterOutTerms = profileFiltering.FilterOutTerms
			}
			if profileFiltering.PreferredTerms != nil {
				filterSettings.PreferredTerms = profileFiltering.PreferredTerms
			}
			if profileFiltering.NonPreferredTerms != nil {
				filterSettings.NonPreferredTerms = profileFiltering.NonPreferredTerms
			}
			if profileFiltering.DownloadPreferredTerms != nil {
				filterSettings.DownloadPreferredTerms = profileFiltering.DownloadPreferredTerms
			}
			debrid.ApplyUserFilterOverrides(&filterSettings, profileFiltering)
			if userSettings.Display.BypassFilteringForAIOStreamsOnly != nil {
				overrides.BypassFilteringForAIOStreamsOnly = userSettings.Display.BypassFilteringForAIOStreamsOnly
			}
			if userSettings.Playback.MaxResultsPerResolution != nil {
				overrides.MaxResultsPerResolution = userSettings.Playback.MaxResultsPerResolution
			}
			profileAnime := userSettings.AnimeFiltering
			if profileAnime.AnimeLanguageEnabled != nil {
				animeSettings.AnimeLanguageEnabled = profileAnime.AnimeLanguageEnabled
			}
			if profileAnime.AnimePreferredLanguage != nil {
				animeSettings.AnimePreferredLanguage = profileAnime.AnimePreferredLanguage
			}
		}
	}

	// Layer 3: Client settings override profile (field-by-field, only if set)
	var adaptivePlayback *models.AdaptivePlaybackSettings
	if clientID != "" && s.clientSettings != nil {
		clientSettings, err := s.clientSettings.Get(clientID, userID)
		if err != nil {
			log.Printf("[indexer] failed to get client settings for %s: %v", clientID, err)
		} else if clientSettings != nil && !clientSettings.IsEmpty() {
			adaptivePlayback = clientSettings.AdaptivePlayback
			log.Printf("[indexer] applying per-client filtering overrides for client %s", clientID)
			if clientSettings.MaxSizeMovieGB != nil {
				filterSettings.MaxSizeMovieGB = clientSettings.MaxSizeMovieGB
			}
			if clientSettings.MaxSizeEpisodeGB != nil {
				filterSettings.MaxSizeEpisodeGB = clientSettings.MaxSizeEpisodeGB
			}
			if clientSettings.MaxResolution != nil {
				filterSettings.MaxResolution = models.StringPtr(*clientSettings.MaxResolution)
			}
			if clientSettings.HDRDVPolicy != nil {
				filterSettings.HDRDVPolicy = *clientSettings.HDRDVPolicy
			}
			if clientSettings.RequiredTerms != nil {
				filterSettings.RequiredTerms = *clientSettings.RequiredTerms
			}
			if clientSettings.FilterOutTerms != nil {
				filterSettings.FilterOutTerms = *clientSettings.FilterOutTerms
			}
			if clientSettings.PreferredTerms != nil {
				filterSettings.PreferredTerms = *clientSettings.PreferredTerms
			}
			if clientSettings.NonPreferredTerms != nil {
				filterSettings.NonPreferredTerms = *clientSettings.NonPreferredTerms
			}
			if clientSettings.DownloadPreferredTerms != nil {
				filterSettings.DownloadPreferredTerms = *clientSettings.DownloadPreferredTerms
			}
			if clientSettings.UnknownTrackPolicy != nil {
				filterSettings.UnknownTrackPolicy = *clientSettings.UnknownTrackPolicy
			}
			if clientSettings.RealDebridRestrictedTermsFilterEnabled != nil {
				filterSettings.RealDebridRestrictedTermsFilterEnabled = clientSettings.RealDebridRestrictedTermsFilterEnabled
			}
			if clientSettings.BypassFilteringForAIOStreamsOnly != nil {
				overrides.BypassFilteringForAIOStreamsOnly = clientSettings.BypassFilteringForAIOStreamsOnly
			}
			if clientSettings.MaxResultsPerResolution != nil {
				overrides.MaxResultsPerResolution = clientSettings.MaxResultsPerResolution
			}
			if clientSettings.AnimeLanguageEnabled != nil {
				animeSettings.AnimeLanguageEnabled = clientSettings.AnimeLanguageEnabled
			}
			if clientSettings.AnimePreferredLanguage != nil {
				animeSettings.AnimePreferredLanguage = clientSettings.AnimePreferredLanguage
			}
		}
	}

	// Layer 4: apply durable display capability plus volatile request throughput.
	models.ComputeAdaptiveCaps(
		models.BoolVal(filterSettings.AdaptivePlaybackEnabled, globalSettings.Filtering.AdaptivePlaybackEnabled),
		models.FloatVal(filterSettings.AdaptiveTargetBufferFactor, globalSettings.Filtering.AdaptiveTargetBufferFactor),
		models.AdaptiveSettingsForRequest(adaptivePlayback, throughput),
		time.Now(),
	).ApplyTo(&filterSettings)

	return filterSettings, animeSettings, overrides
}

func (s *Service) getEffectiveFilterBundle(userID, clientID string, throughput *models.AdaptiveThroughputContext, globalSettings config.Settings) (effectiveFilterBundle, models.AnimeFilteringSettings, effectiveOverrides) {
	base, animeSettings, overrides := s.getEffectiveFilterSettings(userID, clientID, throughput, globalSettings)
	bundle := effectiveFilterBundle{Default: base, Debrid: base, Usenet: base}
	var adaptivePlayback *models.AdaptivePlaybackSettings

	splitByService := globalSettings.Filtering.SplitByService
	if splitByService {
		if globalSettings.Filtering.Debrid != nil {
			debridFilter := filterSettingsFromConfig(*globalSettings.Filtering.Debrid)
			debrid.ApplyUserFilterOverrides(&bundle.Debrid, debridFilter)
		}
		if globalSettings.Filtering.Usenet != nil {
			usenetFilter := filterSettingsFromConfig(*globalSettings.Filtering.Usenet)
			debrid.ApplyUserFilterOverrides(&bundle.Usenet, usenetFilter)
		}
	}

	if userID != "" && s.userSettings != nil {
		userSettings, err := s.userSettings.Get(userID)
		if err != nil {
			log.Printf("[indexer] failed to get user split filtering settings for %s: %v", userID, err)
		} else if userSettings != nil {
			if userSettings.Filtering.SplitByService != nil {
				splitByService = *userSettings.Filtering.SplitByService
			}
			if splitByService {
				if userSettings.Filtering.Debrid != nil {
					debrid.ApplyUserFilterOverrides(&bundle.Debrid, *userSettings.Filtering.Debrid)
				}
				if userSettings.Filtering.Usenet != nil {
					debrid.ApplyUserFilterOverrides(&bundle.Usenet, *userSettings.Filtering.Usenet)
				}
			}
		}
	}

	if clientID != "" && s.clientSettings != nil {
		clientSettings, err := s.clientSettings.Get(clientID, userID)
		if err != nil {
			log.Printf("[indexer] failed to get client split filtering settings for %s: %v", clientID, err)
		} else if clientSettings != nil {
			if clientSettings.SplitByService != nil {
				splitByService = *clientSettings.SplitByService
			}
			adaptivePlayback = clientSettings.AdaptivePlayback
			if splitByService {
				debrid.ApplyClientFilterOverrides(&bundle.Debrid, clientSettings.Debrid)
				debrid.ApplyClientFilterOverrides(&bundle.Usenet, clientSettings.Usenet)
			}
		}
	}

	if !splitByService {
		bundle.Debrid = bundle.Default
		bundle.Usenet = bundle.Default
	}

	caps := models.ComputeAdaptiveCaps(
		models.BoolVal(base.AdaptivePlaybackEnabled, globalSettings.Filtering.AdaptivePlaybackEnabled),
		models.FloatVal(base.AdaptiveTargetBufferFactor, globalSettings.Filtering.AdaptiveTargetBufferFactor),
		models.AdaptiveSettingsForRequest(adaptivePlayback, throughput),
		time.Now(),
	)
	caps.ApplyTo(&bundle.Default)
	caps.ApplyTo(&bundle.Debrid)
	caps.ApplyTo(&bundle.Usenet)
	bundle.caps = caps

	return bundle, animeSettings, overrides
}

// getEffectiveRankingCriteria returns the ranking criteria to use for sorting search results.
// Settings cascade: Global -> Profile -> Client (most specific wins)
func (s *Service) getEffectiveRankingCriteria(userID, clientID string, globalSettings config.Settings) []config.RankingCriterion {
	// Start with global settings
	criteria := make([]config.RankingCriterion, len(globalSettings.Ranking.Criteria))
	copy(criteria, globalSettings.Ranking.Criteria)

	// If no criteria configured, use defaults
	if len(criteria) == 0 {
		criteria = config.DefaultRankingCriteria()
	}

	// Layer 2: Profile settings override global
	if userID != "" && s.userSettings != nil {
		userSettings, err := s.userSettings.Get(userID)
		if err != nil {
			log.Printf("[indexer] failed to get user settings for ranking %s: %v", userID, err)
		} else if userSettings != nil && userSettings.Ranking != nil && len(userSettings.Ranking.Criteria) > 0 {
			log.Printf("[indexer] applying per-user ranking settings for user %s", userID)
			criteria = applyUserRankingOverrides(criteria, userSettings.Ranking.Criteria)
		}
	}

	// Layer 3: Client settings override profile
	if clientID != "" && s.clientSettings != nil {
		clientSettings, err := s.clientSettings.Get(clientID, userID)
		if err != nil {
			log.Printf("[indexer] failed to get client settings for ranking %s: %v", clientID, err)
		} else if clientSettings != nil && clientSettings.RankingCriteria != nil && len(*clientSettings.RankingCriteria) > 0 {
			log.Printf("[indexer] applying per-client ranking settings for client %s", clientID)
			criteria = applyClientRankingOverrides(criteria, *clientSettings.RankingCriteria)
		}
	}

	// Sort by Order field
	sort.SliceStable(criteria, func(i, j int) bool {
		return criteria[i].Order < criteria[j].Order
	})

	return criteria
}

func sortedRankingCriteria(criteria []config.RankingCriterion) []config.RankingCriterion {
	out := append([]config.RankingCriterion(nil), criteria...)
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Order < out[j].Order
	})
	return out
}

func rankingCriteriaFromConfig(settings config.RankingSettings, fallback []config.RankingCriterion) []config.RankingCriterion {
	if len(settings.Criteria) == 0 {
		return append([]config.RankingCriterion(nil), fallback...)
	}
	return sortedRankingCriteria(settings.Criteria)
}

func (s *Service) getEffectiveRankingBundle(userID, clientID string, globalSettings config.Settings) effectiveRankingBundle {
	base := s.getEffectiveRankingCriteria(userID, clientID, globalSettings)
	bundle := effectiveRankingBundle{
		Default:            base,
		Debrid:             base,
		Usenet:             base,
		NewestReleaseFirst: globalSettings.Ranking.NewestReleaseFirst,
	}

	splitByService := globalSettings.Ranking.SplitByService
	if splitByService {
		if globalSettings.Ranking.Debrid != nil {
			bundle.Debrid = rankingCriteriaFromConfig(*globalSettings.Ranking.Debrid, base)
		}
		if globalSettings.Ranking.Usenet != nil {
			bundle.Usenet = rankingCriteriaFromConfig(*globalSettings.Ranking.Usenet, base)
		}
	}

	if userID != "" && s.userSettings != nil {
		userSettings, err := s.userSettings.Get(userID)
		if err != nil {
			log.Printf("[indexer] failed to get user split ranking settings for %s: %v", userID, err)
		} else if userSettings != nil && userSettings.Ranking != nil {
			if userSettings.Ranking.NewestReleaseFirst != nil {
				bundle.NewestReleaseFirst = *userSettings.Ranking.NewestReleaseFirst
			}
			if userSettings.Ranking.SplitByService != nil {
				splitByService = *userSettings.Ranking.SplitByService
			}
			if splitByService {
				if userSettings.Ranking.Debrid != nil && len(userSettings.Ranking.Debrid.Criteria) > 0 {
					bundle.Debrid = applyUserRankingOverrides(bundle.Debrid, userSettings.Ranking.Debrid.Criteria)
					bundle.Debrid = sortedRankingCriteria(bundle.Debrid)
				}
				if userSettings.Ranking.Usenet != nil && len(userSettings.Ranking.Usenet.Criteria) > 0 {
					bundle.Usenet = applyUserRankingOverrides(bundle.Usenet, userSettings.Ranking.Usenet.Criteria)
					bundle.Usenet = sortedRankingCriteria(bundle.Usenet)
				}
			}
		}
	}

	if clientID != "" && s.clientSettings != nil {
		clientSettings, err := s.clientSettings.Get(clientID, userID)
		if err != nil {
			log.Printf("[indexer] failed to get client split ranking settings for %s: %v", clientID, err)
		} else if clientSettings != nil {
			if clientSettings.NewestReleaseFirst != nil {
				bundle.NewestReleaseFirst = *clientSettings.NewestReleaseFirst
			}
			if clientSettings.RankingSplitByService != nil {
				splitByService = *clientSettings.RankingSplitByService
			}
			if splitByService {
				if clientSettings.DebridRankingCriteria != nil && len(*clientSettings.DebridRankingCriteria) > 0 {
					bundle.Debrid = applyClientRankingOverrides(bundle.Debrid, *clientSettings.DebridRankingCriteria)
					bundle.Debrid = sortedRankingCriteria(bundle.Debrid)
				}
				if clientSettings.UsenetRankingCriteria != nil && len(*clientSettings.UsenetRankingCriteria) > 0 {
					bundle.Usenet = applyClientRankingOverrides(bundle.Usenet, *clientSettings.UsenetRankingCriteria)
					bundle.Usenet = sortedRankingCriteria(bundle.Usenet)
				}
			}
		}
	}

	if !splitByService {
		bundle.Debrid = bundle.Default
		bundle.Usenet = bundle.Default
	}

	return bundle
}

func (s *Service) getEffectiveMetadataLanguage(userID string, globalSettings config.Settings) string {
	primary := globalSettings.Metadata.EffectivePrimaryLanguage()
	if userID == "" || s.userSettings == nil {
		return primary
	}
	userSettings, err := s.userSettings.Get(userID)
	if err != nil {
		log.Printf("[indexer] failed to get user settings for metadata language %s: %v", userID, err)
		return primary
	}
	if userSettings == nil {
		return primary
	}
	profileLanguage := strings.TrimSpace(userSettings.Metadata.PrimaryLanguage)
	if profileLanguage == "" {
		return primary
	}
	for _, lang := range globalSettings.Metadata.Language {
		if strings.EqualFold(strings.TrimSpace(lang), profileLanguage) {
			return strings.TrimSpace(lang)
		}
	}
	return primary
}

// applyUserRankingOverrides applies user-level ranking overrides to the base criteria.
func applyUserRankingOverrides(base []config.RankingCriterion, overrides []models.UserRankingCriterion) []config.RankingCriterion {
	result := make([]config.RankingCriterion, len(base))
	copy(result, base)

	overrideMap := make(map[config.RankingCriterionID]models.UserRankingCriterion)
	for _, o := range overrides {
		overrideMap[o.ID] = o
	}

	for i := range result {
		if override, ok := overrideMap[result[i].ID]; ok {
			if override.Enabled != nil {
				result[i].Enabled = *override.Enabled
			}
			if override.Order != nil {
				result[i].Order = *override.Order
			}
		}
	}

	return result
}

// applyClientRankingOverrides applies client-level ranking overrides to the base criteria.
func applyClientRankingOverrides(base []config.RankingCriterion, overrides []models.ClientRankingCriterion) []config.RankingCriterion {
	result := make([]config.RankingCriterion, len(base))
	copy(result, base)

	overrideMap := make(map[config.RankingCriterionID]models.ClientRankingCriterion)
	for _, o := range overrides {
		overrideMap[o.ID] = o
	}

	for i := range result {
		if override, ok := overrideMap[result[i].ID]; ok {
			if override.Enabled != nil {
				result[i].Enabled = *override.Enabled
			}
			if override.Order != nil {
				result[i].Order = *override.Order
			}
		}
	}

	return result
}
