package config

import (
	"encoding/json"
	"strings"
)

func (ld *settingsLoad) migrateRawSettings() (done bool) {

	// First, try to decode into a raw map to check for old format

	dec := json.NewDecoder(ld.f)
	if err := dec.Decode(&ld.raw); err != nil {
		ld.ret0, ld.ret1 = Settings{}, err
		return true
	}
	ld.m.migrateDryRunDetailsRaw(ld.raw)

	// Check if usenet is an object (old format) instead of array
	if usenetRaw, ok := ld.raw["usenet"].(map[string]interface{}); ok {
		// Migrate old single usenet config to array format
		if host, _ := usenetRaw["host"].(string); strings.TrimSpace(host) != "" {
			// Convert to array format
			ld.raw["usenet"] = []interface{}{usenetRaw}
			// Add Name field if not present
			if _, hasName := usenetRaw["name"]; !hasName {
				if arr, ok := ld.raw["usenet"].([]interface{}); ok && len(arr) > 0 {
					if obj, ok := arr[0].(map[string]interface{}); ok {
						obj["name"] = "Primary"
					}
				}
			}
			// Add Enabled field if not present
			if _, hasEnabled := usenetRaw["enabled"]; !hasEnabled {
				if arr, ok := ld.raw["usenet"].([]interface{}); ok && len(arr) > 0 {
					if obj, ok := arr[0].(map[string]interface{}); ok {
						obj["enabled"] = true
					}
				}
			}
		} else {
			// Empty config, convert to empty array
			ld.raw["usenet"] = []interface{}{}
		}
	}

	// Ensure UI settings exist with sensible defaults
	if uiRaw, ok := ld.raw["ui"]; ok {
		if uiMap, ok := uiRaw.(map[string]interface{}); ok {
			if _, has := uiMap["loadingAnimationEnabled"]; !has {
				uiMap["loadingAnimationEnabled"] = true
			}
		} else {
			ld.raw["ui"] = map[string]interface{}{"loadingAnimationEnabled": true}
		}
	} else {
		ld.raw["ui"] = map[string]interface{}{"loadingAnimationEnabled": true}
	}

	migrateLiveSourcesRaw(ld.raw)
	migrateNavigationTabVisibilitySystemTabs(ld.raw)
	migrateNavigationTabVisibilityWatchlist(ld.raw)
	migrateNavigationTabVisibilitySports(ld.raw)

	if metadataRaw, ok := ld.raw["metadata"].(map[string]interface{}); ok {
		var migratedPrimary string
		switch lang := metadataRaw["language"].(type) {
		case string:
			trimmed := strings.TrimSpace(lang)
			if trimmed == "" {
				trimmed = "eng"
			}
			metadataRaw["language"] = []interface{}{trimmed}
			migratedPrimary = trimmed
		case []interface{}:
			normalized := make([]interface{}, 0, len(lang))
			seen := map[string]bool{}
			for _, item := range lang {
				value, ok := item.(string)
				if !ok {
					continue
				}
				value = strings.TrimSpace(value)
				if value == "" {
					continue
				}
				key := strings.ToLower(value)
				if seen[key] {
					continue
				}
				seen[key] = true
				normalized = append(normalized, value)
			}
			if len(normalized) == 0 {
				normalized = []interface{}{"eng"}
			}
			metadataRaw["language"] = normalized
			if first, ok := normalized[0].(string); ok {
				migratedPrimary = first
			}
		case nil:
			metadataRaw["language"] = []interface{}{"eng"}
			migratedPrimary = "eng"
		}
		if strings.TrimSpace(migratedPrimary) == "" {
			migratedPrimary = "eng"
		}
		if primary, ok := metadataRaw["primaryLanguage"].(string); !ok || strings.TrimSpace(primary) == "" {
			metadataRaw["primaryLanguage"] = migratedPrimary
		}
	} else {
		ld.raw["metadata"] = map[string]interface{}{"language": []interface{}{"eng"}, "primaryLanguage": "eng"}
	}

	// Apply versioned migrations (settings field relocations)
	MigrateRawSettings(ld.raw)

	// Migrate servicePriority from streaming to filtering (moved to Ranking & Filtering section)
	if streamingRaw, ok := ld.raw["streaming"].(map[string]interface{}); ok {
		if servicePriority, hasPriority := streamingRaw["servicePriority"]; hasPriority {
			// Move it to filtering section
			if filteringRaw, ok := ld.raw["filtering"].(map[string]interface{}); ok {
				if _, alreadySet := filteringRaw["servicePriority"]; !alreadySet {
					filteringRaw["servicePriority"] = servicePriority
				}
			} else {
				ld.raw["filtering"] = map[string]interface{}{"servicePriority": servicePriority}
			}
			// Remove from streaming
			delete(streamingRaw, "servicePriority")
		}
	}

	// Backfill LAN discovery (default on) and security defaults for installs
	// that predate these fields. Explicitly stored values are preserved.
	if serverRaw, ok := ld.raw["server"].(map[string]interface{}); ok {
		if _, has := serverRaw["lanDiscoveryEnabled"]; !has {
			serverRaw["lanDiscoveryEnabled"] = true
		}
	}
	if securityRaw, ok := ld.raw["security"].(map[string]interface{}); ok {
		if _, has := securityRaw["profileUnlockTtlHours"]; !has {
			securityRaw["profileUnlockTtlHours"] = DefaultProfileUnlockTTLHours
		}
	} else {
		ld.raw["security"] = map[string]interface{}{
			"enforceProfilePins":    false,
			"profileUnlockTtlHours": DefaultProfileUnlockTTLHours,
		}
	}

	// The bridge's autoAvoidVideoTranscoding boolean became the
	// avoidVideoTranscoding switch: on inherits the server-wide setting (on by
	// default, as the boolean was), off stays off.
	if bridgeRaw, ok := ld.raw["jellyfinBridge"].(map[string]interface{}); ok {
		if _, has := bridgeRaw["avoidVideoTranscoding"]; !has {
			if old, ok := bridgeRaw["autoAvoidVideoTranscoding"].(bool); ok {
				bridgeRaw["avoidVideoTranscoding"] = string(PreferenceInherit)
				if !old {
					bridgeRaw["avoidVideoTranscoding"] = string(PreferenceOff)
				}
			}
		}
	}
	// Transmux.avoidVideoTranscoding defaults to on; settings saved before it
	// existed would otherwise read it as off.
	if transmuxRaw, ok := ld.raw["transmux"].(map[string]interface{}); ok {
		if _, has := transmuxRaw["avoidVideoTranscoding"]; !has {
			transmuxRaw["avoidVideoTranscoding"] = true
		}
	} else if _, has := ld.raw["transmux"]; !has {
		ld.raw["transmux"] = map[string]interface{}{"avoidVideoTranscoding": true}
	}

	// Backfill Jellyfin bridge defaults for installs that predate the section;
	// toggles that default to on would otherwise read as off.
	bridgeDefaults := map[string]interface{}{
		"port":                    8096,
		"serverName":              "mediastorm",
		"playbackInfoWaitSeconds": 20,
		"udpDiscovery":            true,
		"quickConnect":            true,
		"copyHevc":                true,
		"copyHdr":                 true,
		"copyDolbyVision":         true,
		"avoidVideoTranscoding":   string(PreferenceInherit),
		"releaseVersions":         15,
	}
	if bridgeRaw, ok := ld.raw["jellyfinBridge"].(map[string]interface{}); ok {
		for key, value := range bridgeDefaults {
			if _, has := bridgeRaw[key]; !has {
				bridgeRaw[key] = value
			}
		}
	} else {
		ld.raw["jellyfinBridge"] = bridgeDefaults
	}

	// Backfill the search and resolution race policy defaults for installs that
	// predate these fields. Preserve any explicitly stored values.
	if streamingRaw, ok := ld.raw["streaming"].(map[string]interface{}); ok {
		if _, has := streamingRaw["resolveFirstReadySource"]; !has {
			streamingRaw["resolveFirstReadySource"] = true
		}
		if _, has := streamingRaw["maxAlternateTitleSearches"]; !has {
			streamingRaw["maxAlternateTitleSearches"] = 1
		}
		if _, has := streamingRaw["resolutionSettleWindowMs"]; !has {
			streamingRaw["resolutionSettleWindowMs"] = 250
		}
		if _, has := streamingRaw["resolutionEndRaceEarly"]; !has {
			streamingRaw["resolutionEndRaceEarly"] = true
		}
	} else {
		ld.raw["streaming"] = map[string]interface{}{
			"resolveFirstReadySource":   true,
			"searchMode":                string(SearchModeAccurate),
			"maxAlternateTitleSearches": 1,
			"resolutionSettleWindowMs":  250,
			"resolutionEndRaceEarly":    true,
		}
	}

	// Migrate excludeHdr (bool) to hdrDvPolicy (string enum)
	if filteringRaw, ok := ld.raw["filtering"].(map[string]interface{}); ok {
		if _, exists := filteringRaw["realDebridRestrictedTermsFilterEnabled"]; !exists {
			filteringRaw["realDebridRestrictedTermsFilterEnabled"] = true
		}
		// Only migrate if hdrDvPolicy is not already set
		if _, hasPolicy := filteringRaw["hdrDvPolicy"]; !hasPolicy {
			if excludeHdr, hasExclude := filteringRaw["excludeHdr"]; hasExclude {
				if exclude, ok := excludeHdr.(bool); ok && exclude {
					// excludeHdr: true means exclude all HDR/DV content
					// This maps to NOT having any inclusion policy, but since we now
					// have inclusion policies, we'll need to handle this in the filtering logic
					// For backwards compatibility, we don't have a "exclude all HDR" option,
					// so we'll set it to "none" (no exclusion) and let the user reconfigure
					filteringRaw["hdrDvPolicy"] = "none"
				} else {
					// excludeHdr: false means include HDR content, map to "none" (no exclusion)
					filteringRaw["hdrDvPolicy"] = "none"
				}
				delete(filteringRaw, "excludeHdr")
			}
		}
	} else {
		ld.raw["filtering"] = map[string]interface{}{
			"adaptivePlaybackEnabled":                true,
			"adaptiveTargetBufferFactor":             0.7,
			"realDebridRestrictedTermsFilterEnabled": true,
		}
	}

	// Migrate anime settings from filtering to animeFiltering
	if filteringRaw, ok := ld.raw["filtering"].(map[string]interface{}); ok {
		if _, hasNew := ld.raw["animeFiltering"]; !hasNew {
			animeFiltering := map[string]interface{}{}
			if v, ok := filteringRaw["animeLanguageEnabled"]; ok {
				animeFiltering["animeLanguageEnabled"] = v
				delete(filteringRaw, "animeLanguageEnabled")
			}
			if v, ok := filteringRaw["animePreferredLanguage"]; ok {
				animeFiltering["animePreferredLanguage"] = v
				delete(filteringRaw, "animePreferredLanguage")
			}
			if len(animeFiltering) > 0 {
				ld.raw["animeFiltering"] = animeFiltering
			}
		}
	}
	return false
}
