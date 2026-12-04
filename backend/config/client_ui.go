package config

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// Bounds for ClientUISettings values. Enum-ish strings are opaque to the
// backend (clients own the values and ignore unknown ones), so only their
// size is checked.
const (
	ClientUIMaxStringLen = 64
	ClientUIMaxListLen   = 64
	ClientUIMaxMapLen    = 256
	ClientUIMinScale     = 0.5
	ClientUIMaxScale     = 1.5
)

// ClientUISettings holds native-client UI defaults synced from the backend.
// Every field is a pointer (or nil-able slice/map) so nil means "inherit":
// operator defaults (global settings) fill unset profile values, and native
// clients layer their own device-local override on top of the resolved value.
type ClientUISettings struct {
	NavigationTabOrder     *[]string          `json:"navigationTabOrder,omitempty"`
	MenuStyle              *string            `json:"menuStyle,omitempty"`
	AutoSwitchSources      *bool              `json:"autoSwitchSources,omitempty"`
	SportsSpoilerMode      *string            `json:"sportsSpoilerMode,omitempty"`
	HomeLogoScale          *float64           `json:"homeLogoScale,omitempty"`
	DetailsLogoScale       *float64           `json:"detailsLogoScale,omitempty"`
	ShelfStyles            *map[string]string `json:"shelfStyles,omitempty"`
	StyleCardSizes         *map[string]string `json:"styleCardSizes,omitempty"`
	CardText               *string            `json:"cardText,omitempty"`
	HeroTextSize           *string            `json:"heroTextSize,omitempty"`
	ExpandedCardInfo       *bool              `json:"expandedCardInfo,omitempty"`
	AnimateExpansion       *bool              `json:"animateExpansion,omitempty"`
	ViewSwitcher           *bool              `json:"viewSwitcher,omitempty"`
	FocusedInfo            *bool              `json:"focusedInfo,omitempty"`
	ShelfTransition        *string            `json:"shelfTransition,omitempty"`
	PeekNextRow            *bool              `json:"peekNextRow,omitempty"`
	DefaultHomeViewID      *string            `json:"defaultHomeViewId,omitempty"`
	GridCardSize           *string            `json:"gridCardSize,omitempty"`
	DetailsButtonsInMore   *[]string          `json:"detailsButtonsInMore,omitempty"`
	DetailsQualityToRow    *bool              `json:"detailsQualityToRow,omitempty"`
	LiveGuidePreview       *string            `json:"liveGuidePreview,omitempty"`
	LiveGuideModeTV        *string            `json:"liveGuideModeTV,omitempty"`
	LiveGuideModeMobile    *string            `json:"liveGuideModeMobile,omitempty"`
	ShowClock              *bool              `json:"showClock,omitempty"`
	DownloadsDeleteWatched *bool              `json:"downloadsDeleteWatched,omitempty"`
	PlayerBackgroundAudio  *bool              `json:"playerBackgroundAudio,omitempty"`
	MobileListsKind        *string            `json:"mobileListsKind,omitempty"`
	MobileFilmographySort  *string            `json:"mobileFilmographySort,omitempty"`
}

// IsEmpty reports whether no field is set.
func (c *ClientUISettings) IsEmpty() bool {
	if c == nil {
		return true
	}
	v := reflect.ValueOf(c).Elem()
	for i := 0; i < v.NumField(); i++ {
		if !v.Field(i).IsNil() {
			return false
		}
	}
	return true
}

// Clone returns a deep copy (nil stays nil).
func (c *ClientUISettings) Clone() *ClientUISettings {
	if c == nil {
		return nil
	}
	out := *c
	src := reflect.ValueOf(c).Elem()
	dst := reflect.ValueOf(&out).Elem()
	for i := 0; i < src.NumField(); i++ {
		f := src.Field(i)
		if f.IsNil() {
			continue
		}
		elem := f.Elem()
		var cp reflect.Value
		switch elem.Kind() {
		case reflect.Slice:
			cp = reflect.MakeSlice(elem.Type(), elem.Len(), elem.Len())
			reflect.Copy(cp, elem)
		case reflect.Map:
			cp = reflect.MakeMapWithSize(elem.Type(), elem.Len())
			iter := elem.MapRange()
			for iter.Next() {
				cp.SetMapIndex(iter.Key(), iter.Value())
			}
		default:
			cp = reflect.New(elem.Type()).Elem()
			cp.Set(elem)
		}
		ptr := reflect.New(elem.Type())
		ptr.Elem().Set(cp)
		dst.Field(i).Set(ptr)
	}
	return &out
}

// WithDefaults returns a copy of c whose nil fields are filled from defaults
// (defaults-only inheritance: a set field always wins). Returns nil when both
// are empty.
func (c *ClientUISettings) WithDefaults(defaults *ClientUISettings) *ClientUISettings {
	out := c.Clone()
	if out == nil {
		out = &ClientUISettings{}
	}
	if def := defaults.Clone(); def != nil {
		dst := reflect.ValueOf(out).Elem()
		src := reflect.ValueOf(def).Elem()
		for i := 0; i < dst.NumField(); i++ {
			if dst.Field(i).IsNil() {
				dst.Field(i).Set(src.Field(i))
			}
		}
	}
	if out.IsEmpty() {
		return nil
	}
	return out
}

// Validate rejects values outside the bounds. Scales are not rejected
// (Normalize clamps them) unless they are not finite numbers.
func (c *ClientUISettings) Validate() error {
	if c == nil {
		return nil
	}
	v := reflect.ValueOf(c).Elem()
	t := v.Type()
	for i := 0; i < v.NumField(); i++ {
		f := v.Field(i)
		if f.IsNil() {
			continue
		}
		name := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]
		elem := f.Elem()
		switch elem.Kind() {
		case reflect.String:
			if len(elem.String()) > ClientUIMaxStringLen {
				return fmt.Errorf("clientUI.%s exceeds %d characters", name, ClientUIMaxStringLen)
			}
		case reflect.Float64:
			x := elem.Float()
			if x != x || x > 1e9 || x < -1e9 {
				return fmt.Errorf("clientUI.%s is not a valid number", name)
			}
		case reflect.Slice:
			if elem.Len() > ClientUIMaxListLen {
				return fmt.Errorf("clientUI.%s exceeds %d entries", name, ClientUIMaxListLen)
			}
			for j := 0; j < elem.Len(); j++ {
				if len(elem.Index(j).String()) > ClientUIMaxStringLen {
					return fmt.Errorf("clientUI.%s entry exceeds %d characters", name, ClientUIMaxStringLen)
				}
			}
		case reflect.Map:
			if elem.Len() > ClientUIMaxMapLen {
				return fmt.Errorf("clientUI.%s exceeds %d entries", name, ClientUIMaxMapLen)
			}
			iter := elem.MapRange()
			for iter.Next() {
				if len(iter.Key().String()) > ClientUIMaxStringLen || len(iter.Value().String()) > ClientUIMaxStringLen {
					return fmt.Errorf("clientUI.%s entry exceeds %d characters", name, ClientUIMaxStringLen)
				}
			}
		}
	}
	return nil
}

// Normalize trims strings, clamps scales to [0.5, 1.5] and truncates
// over-long strings, lists and maps so stored values always satisfy the
// bounds even when they did not come through Validate (e.g. admin saves).
// Empty strings and non-positive scales become nil (inherit).
func (c *ClientUISettings) Normalize() {
	if c == nil {
		return
	}
	for _, p := range []**float64{&c.HomeLogoScale, &c.DetailsLogoScale} {
		if *p == nil {
			continue
		}
		x := **p
		if x != x || x <= 0 {
			*p = nil
			continue
		}
		if x < ClientUIMinScale {
			x = ClientUIMinScale
		} else if x > ClientUIMaxScale {
			x = ClientUIMaxScale
		}
		*p = &x
	}
	v := reflect.ValueOf(c).Elem()
	for i := 0; i < v.NumField(); i++ {
		f := v.Field(i)
		if f.IsNil() {
			continue
		}
		elem := f.Elem()
		switch elem.Kind() {
		case reflect.String:
			// Empty enum strings carry no value: treat them as "inherit".
			if s := clampClientUIString(elem.String()); s == "" {
				f.Set(reflect.Zero(f.Type()))
			} else {
				elem.SetString(s)
			}
		case reflect.Slice:
			items := make([]string, 0, elem.Len())
			for j := 0; j < elem.Len() && len(items) < ClientUIMaxListLen; j++ {
				if s := clampClientUIString(elem.Index(j).String()); s != "" {
					items = append(items, s)
				}
			}
			elem.Set(reflect.ValueOf(items))
		case reflect.Map:
			keys := make([]string, 0, elem.Len())
			iter := elem.MapRange()
			for iter.Next() {
				keys = append(keys, iter.Key().String())
			}
			sort.Strings(keys)
			m := make(map[string]string, len(keys))
			for _, k := range keys {
				if len(m) >= ClientUIMaxMapLen {
					break
				}
				ck := clampClientUIString(k)
				if ck == "" {
					continue
				}
				m[ck] = clampClientUIString(elem.MapIndex(reflect.ValueOf(k)).String())
			}
			elem.Set(reflect.ValueOf(m))
		}
	}
}

func clampClientUIString(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= ClientUIMaxStringLen {
		return s
	}
	// Cut on a rune boundary.
	cut := ClientUIMaxStringLen
	for cut > 0 && !utf8RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }
