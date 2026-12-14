package handlers

import (
	resultfilter "novastream/utils/filter"
)

var settingsSchemaFiltering = map[string]interface{}{
	"label":       "Result Quality",
	"icon":        "filter",
	"group":       "searchFiltering",
	"order":       1,
	"description": "<strong>Regex format:</strong> Plain text performs a case-insensitive substring match. To use a regex, wrap the complete pattern in forward slashes, for example <code>/\\bREMUX\\b/</code>. Do not add JavaScript flags such as <code>/pattern/i</code>; matching is already case-insensitive. Preferred-term weights are set with the weight control.",
	"fields": map[string]interface{}{
		"maxSizeMovieGb":   map[string]interface{}{"type": "number", "label": "Max Movie Size (GB)", "description": "Maximum movie file size (0 = no limit)"},
		"maxSizeEpisodeGb": map[string]interface{}{"type": "number", "label": "Max Episode Size (GB)", "description": "Maximum episode file size (0 = no limit)"},
		"maxResolution":    map[string]interface{}{"type": "select", "label": "Max Resolution", "options": []string{"", "480p", "720p", "1080p", "2160p"}, "description": "Maximum resolution (empty = no limit)"},
		"splitByService":   map[string]interface{}{"type": "boolean", "label": "Split Debrid/Usenet Settings", "description": "Use separate ranking/filtering values for Debrid and Usenet results. When disabled, the shared settings above apply to all results.", "order": 99},
		"hdrDvPolicy": map[string]interface{}{
			"type":  "select",
			"label": "HDR/DV Policy",
			"options": []map[string]string{
				{"value": "hdr_dv", "label": "All content"},
				{"value": "hdr", "label": "SDR + HDR only"},
				{"value": "none", "label": "SDR only"},
			},
			"description": "Content filtering: 'All content' allows everything. 'SDR + HDR only' excludes DV profile 5 (detected at probe time). 'SDR only' excludes all HDR/DV content.",
		},
		"adaptivePlaybackEnabled": map[string]interface{}{
			"type":        "boolean",
			"label":       "Adaptive Playback",
			"description": "Auto-cap each client's max stream size (from its measured connection speed) and HDR/DV policy (from its display capability). Clients report their own measurements; caps apply at search time. Overrides the size/HDR limits above for that client.",
			"order":       10,
		},
		"adaptiveTargetBufferFactor": map[string]interface{}{
			"type":        "number",
			"label":       "Adaptive Buffer Factor",
			"description": "Fraction of measured throughput a stream's average bitrate may use and still be considered comfortably streamable (0-1, default 0.7). Lower = stricter size caps.",
			"min":         0.1,
			"max":         1.0,
			"step":        0.05,
			"order":       11,
		},
		"realDebridRestrictedTermsFilterEnabled": map[string]interface{}{
			"type":        "boolean",
			"label":       "Skip Real-Debrid Restricted Releases",
			"description": "Skip Real-Debrid resolution for filenames containing WEB-DL, WEB.x264 or WEB.H264 exactly as written (case-sensitive), or WEBRip, BDRip, HDRip, DVDRip, HDTV.x264, HDTV.XviD, BluRay.x264 or a resolution followed by BluRay.DTS (any case). Matching results remain available to all other providers.",
			"order":       12,
		},
		"requiredTerms":          map[string]interface{}{"type": "tags", "label": "Required Terms", "description": "At least one of these terms must match for a result to be kept."},
		"filterOutTerms":         map[string]interface{}{"type": "tags", "label": "Filter Out Terms", "description": "Terms that exclude matching results."},
		"preferredTerms":         map[string]interface{}{"type": "weighted-tags", "label": "Preferred Terms", "description": "Terms to prioritize in results. Higher weights have a stronger influence on ranking."},
		"nonPreferredTerms":      map[string]interface{}{"type": "weighted-tags", "label": "Non-Preferred Terms", "description": "Terms to derank in results. Higher weights apply a stronger penalty. The restricted-file quick add can help when Real Debrid is the sole provider.", "quickAddTerm": resultfilter.RealDebridRestrictedReleaseTerm},
		"downloadPreferredTerms": map[string]interface{}{"type": "weighted-tags", "label": "Download Preferred Terms", "description": "Terms to prioritize only during downloads. They do not affect interactive search or playback prequeue ranking."},
		"unknownTrackPolicy": map[string]interface{}{
			"type":  "select",
			"label": "Unknown Track Preference",
			"options": []map[string]string{
				{"value": "none", "label": "Off"},
				{"value": "audio", "label": "Prefer known audio"},
				{"value": "subtitles", "label": "Prefer known subtitles"},
				{"value": "both", "label": "Prefer known audio and subtitles"},
			},
			"description": "During automatic playback selection, probe resolved candidates and try known audio/subtitle language metadata before falling back to unknown candidates. Does not change manual search ordering.",
			"order":       9,
		},
		"preferredScraper": map[string]interface{}{
			"type":        "select",
			"label":       "Preferred Scraper",
			"description": "Boost results from this scraper when the Preferred Scraper ranking criterion is enabled",
			"order":       10,
			"optionsFrom": "torrentScrapers",
		},
		"servicePriority": map[string]interface{}{
			"type":        "select",
			"label":       "Service Priority",
			"description": "Prioritize results from a specific service type when the Service Priority ranking criterion is enabled",
			"options":     []string{"none", "usenet", "debrid"},
			"order":       11,
		},
	},
}

var settingsSchemaFilteringDebrid = map[string]interface{}{
	"label":  "Debrid Filtering",
	"icon":   "filter",
	"parent": "filtering",
	"key":    "debrid",
	"showWhen": map[string]interface{}{
		"field": "filtering.splitByService",
		"value": true,
	},
	"fields": map[string]interface{}{
		"maxSizeMovieGb":         map[string]interface{}{"type": "number", "label": "Max Movie Size (GB)", "description": "Debrid-only maximum movie file size (0 = no limit)"},
		"maxSizeEpisodeGb":       map[string]interface{}{"type": "number", "label": "Max Episode Size (GB)", "description": "Debrid-only maximum episode file size (0 = no limit)"},
		"maxResolution":          map[string]interface{}{"type": "select", "label": "Max Resolution", "options": []string{"", "480p", "720p", "1080p", "2160p"}, "description": "Debrid-only maximum resolution (empty = inherit/no limit)"},
		"hdrDvPolicy":            map[string]interface{}{"type": "select", "label": "HDR/DV Policy", "options": []map[string]string{{"value": "hdr_dv", "label": "All content"}, {"value": "hdr", "label": "SDR + HDR only"}, {"value": "none", "label": "SDR only"}}},
		"requiredTerms":          map[string]interface{}{"type": "tags", "label": "Required Terms"},
		"filterOutTerms":         map[string]interface{}{"type": "tags", "label": "Filter Out Terms"},
		"preferredTerms":         map[string]interface{}{"type": "weighted-tags", "label": "Preferred Terms"},
		"nonPreferredTerms":      map[string]interface{}{"type": "weighted-tags", "label": "Non-Preferred Terms"},
		"downloadPreferredTerms": map[string]interface{}{"type": "weighted-tags", "label": "Download Preferred Terms"},
		"unknownTrackPolicy":     map[string]interface{}{"type": "select", "label": "Unknown Track Preference", "options": []map[string]string{{"value": "none", "label": "Off"}, {"value": "audio", "label": "Prefer known audio"}, {"value": "subtitles", "label": "Prefer known subtitles"}, {"value": "both", "label": "Prefer known audio and subtitles"}}},
	},
}

var settingsSchemaFilteringUsenet = map[string]interface{}{
	"label":  "Usenet Filtering",
	"icon":   "filter",
	"parent": "filtering",
	"key":    "usenet",
	"showWhen": map[string]interface{}{
		"field": "filtering.splitByService",
		"value": true,
	},
	"fields": map[string]interface{}{
		"maxSizeMovieGb":         map[string]interface{}{"type": "number", "label": "Max Movie Size (GB)", "description": "Usenet-only maximum movie file size (0 = no limit)"},
		"maxSizeEpisodeGb":       map[string]interface{}{"type": "number", "label": "Max Episode Size (GB)", "description": "Usenet-only maximum episode file size (0 = no limit)"},
		"maxResolution":          map[string]interface{}{"type": "select", "label": "Max Resolution", "options": []string{"", "480p", "720p", "1080p", "2160p"}, "description": "Usenet-only maximum resolution (empty = inherit/no limit)"},
		"hdrDvPolicy":            map[string]interface{}{"type": "select", "label": "HDR/DV Policy", "options": []map[string]string{{"value": "hdr_dv", "label": "All content"}, {"value": "hdr", "label": "SDR + HDR only"}, {"value": "none", "label": "SDR only"}}},
		"requiredTerms":          map[string]interface{}{"type": "tags", "label": "Required Terms"},
		"filterOutTerms":         map[string]interface{}{"type": "tags", "label": "Filter Out Terms"},
		"preferredTerms":         map[string]interface{}{"type": "weighted-tags", "label": "Preferred Terms"},
		"nonPreferredTerms":      map[string]interface{}{"type": "weighted-tags", "label": "Non-Preferred Terms"},
		"downloadPreferredTerms": map[string]interface{}{"type": "weighted-tags", "label": "Download Preferred Terms"},
		"unknownTrackPolicy":     map[string]interface{}{"type": "select", "label": "Unknown Track Preference", "options": []map[string]string{{"value": "none", "label": "Off"}, {"value": "audio", "label": "Prefer known audio"}, {"value": "subtitles", "label": "Prefer known subtitles"}, {"value": "both", "label": "Prefer known audio and subtitles"}}},
	},
}

var settingsSchemaAnimeFiltering = map[string]interface{}{
	"label": "Anime Preferences",
	"icon":  "globe",
	"group": "searchFiltering",
	"order": 2,
	"fields": map[string]interface{}{
		"animeLanguageEnabled": map[string]interface{}{"type": "boolean", "label": "Anime Language Preference", "description": "When enabled, automatically boost releases matching your preferred language, derank other languages, and filter out raw (unsubtitled) releases for anime content"},
		"animePreferredLanguage": map[string]interface{}{
			"type":  "select",
			"label": "Preferred Anime Language",
			"options": []map[string]string{
				{"value": "eng", "label": "English"},
				{"value": "spa", "label": "Spanish"},
				{"value": "fra", "label": "French"},
				{"value": "deu", "label": "German"},
				{"value": "ita", "label": "Italian"},
				{"value": "por", "label": "Portuguese"},
				{"value": "jpn", "label": "Japanese"},
			},
			"description": "Language to prioritize for anime releases (boosts 'dual audio', preferred language terms; deranks other language terms)",
			"showWhen":    map[string]interface{}{"field": "animeLanguageEnabled", "value": true},
		},
	},
}

var settingsSchemaRanking = map[string]interface{}{
	"label": "Result Order",
	"icon":  "list",
	"group": "searchFiltering",
	"order": 3,
	"fields": map[string]interface{}{
		"newestReleaseFirst": map[string]interface{}{
			"type":        "boolean",
			"label":       "Newest Release First",
			"description": "Sort all search results by source-reported release time, newest first. Supported by Usenet/Newznab, Jackett/Prowlarr, Nyaa, Internet Archive, and Zilean (using its ingestion time). Torrentio, Comet, MediaFusion, AIOStreams, and StremThru do not expose release timestamps; their results are placed after dated results. An explicit profile or device audio language remains first priority. Other ranking criteria are ignored when this is enabled.",
			"order":       0,
		},
		"preferSameRelease": map[string]interface{}{
			"type":        "boolean",
			"label":       "Prefer Same Release as Last Episode",
			"description": "For TV episodes, move results from the release group you last played for that show to the top (same group, source and resolution first), so a season keeps coming from one release line. Both automatic picks and sources you pick by hand count. Quality presets do not override this: the preset filters and ranks first, then matching results move up. Falls back to the normal order when no result matches. Pre-queue uses the full ranked search when this applies.",
			"order":       1,
		},
		"splitByService": map[string]interface{}{"type": "boolean", "label": "Split Debrid/Usenet Ranking", "description": "Rank Debrid and Usenet results independently with their service-specific criteria, then merge the two ordered lists using the shared Overall Ranking criteria."},
	},
}

var settingsSchemaRankingCriteria = map[string]interface{}{
	"label":    "Ranking Criteria",
	"icon":     "shuffle",
	"is_array": true,
	"parent":   "ranking",
	"key":      "criteria",
	"fields": map[string]interface{}{
		"id":      map[string]interface{}{"type": "text", "label": "ID", "description": "Criterion identifier", "readonly": true, "order": 0},
		"name":    map[string]interface{}{"type": "text", "label": "Name", "description": "Criterion name", "readonly": true, "order": 1},
		"enabled": map[string]interface{}{"type": "boolean", "label": "Enabled", "description": "Use this criterion for ranking", "order": 2},
		"order":   map[string]interface{}{"type": "number", "label": "Order", "description": "Sort priority (lower = higher priority)", "order": 3},
	},
}

var settingsSchemaRankingDebridCriteria = map[string]interface{}{
	"label":    "Debrid Ranking Criteria",
	"icon":     "shuffle",
	"is_array": true,
	"parent":   "ranking",
	"key":      "debrid",
	"showWhen": map[string]interface{}{
		"field": "ranking.splitByService",
		"value": true,
	},
	"fields": map[string]interface{}{},
}

var settingsSchemaRankingUsenetCriteria = map[string]interface{}{
	"label":    "Usenet Ranking Criteria",
	"icon":     "shuffle",
	"is_array": true,
	"parent":   "ranking",
	"key":      "usenet",
	"showWhen": map[string]interface{}{
		"field": "ranking.splitByService",
		"value": true,
	},
	"fields": map[string]interface{}{},
}
