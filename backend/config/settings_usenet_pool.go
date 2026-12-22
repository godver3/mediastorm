package config

import "strings"

const (
	UsenetLoadModeFill     = "fill"
	UsenetLoadModeBalanced = "balanced"
)

// UsenetPoolSettings configures how the built-in NNTP pool uses the servers
// in Usenet. A value left out (nil, "" or 0) means the default; loading the
// settings fills it in.
type UsenetPoolSettings struct {
	// LoadMode is "fill" (servers in list order; the next one only takes
	// overflow) or "balanced" (each request to the server expected to
	// deliver soonest, by free connections and recent speed).
	LoadMode string `json:"loadMode"`
	// FillMissingArticles lets playback go on past single articles that are
	// missing or empty on every server (see internal/nzbfilesystem), within
	// the limits below.
	FillMissingArticles *bool `json:"fillMissingArticles,omitempty"`
	MaxMissingInARow    int   `json:"maxMissingInARow,omitempty"`
	MaxMissingPer100MB  int   `json:"maxMissingPer100Mb,omitempty"`
	MaxMissingPerFile   int   `json:"maxMissingPerFile,omitempty"`
}

// DefaultUsenetPoolSettings returns the defaults. An article holds about 700 KB,
// a second or two of video.
func DefaultUsenetPoolSettings() UsenetPoolSettings {
	return UsenetPoolSettings{
		LoadMode:            UsenetLoadModeFill,
		FillMissingArticles: boolPtr(true),
		MaxMissingInARow:    2,
		MaxMissingPer100MB:  5,
		MaxMissingPerFile:   40,
	}
}

// KeepOmitted returns s with the values it leaves out taken from saved.
func (s UsenetPoolSettings) KeepOmitted(saved UsenetPoolSettings) UsenetPoolSettings {
	if strings.TrimSpace(s.LoadMode) == "" {
		s.LoadMode = saved.LoadMode
	}
	if s.FillMissingArticles == nil {
		s.FillMissingArticles = saved.FillMissingArticles
	}
	keepOmittedInt(&s.MaxMissingInARow, saved.MaxMissingInARow)
	keepOmittedInt(&s.MaxMissingPer100MB, saved.MaxMissingPer100MB)
	keepOmittedInt(&s.MaxMissingPerFile, saved.MaxMissingPerFile)
	return s
}

func keepOmittedInt(v *int, saved int) {
	if *v == 0 {
		*v = saved
	}
}

// Normalized returns s with defaults for what is left out and every value
// within its range.
func (s UsenetPoolSettings) Normalized() UsenetPoolSettings {
	if strings.EqualFold(strings.TrimSpace(s.LoadMode), UsenetLoadModeBalanced) {
		s.LoadMode = UsenetLoadModeBalanced
	} else {
		s.LoadMode = UsenetLoadModeFill
	}
	s = s.KeepOmitted(DefaultUsenetPoolSettings())
	s.MaxMissingInARow = min(max(s.MaxMissingInARow, 1), 20)
	s.MaxMissingPer100MB = min(max(s.MaxMissingPer100MB, 1), 100)
	s.MaxMissingPerFile = min(max(s.MaxMissingPerFile, 1), 1000)
	return s
}
