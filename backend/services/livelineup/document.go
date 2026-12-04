// Package livelineup holds the Live TV lineup: which categories and channels a
// profile sees, what they are called and in what order.
//
// A lineup is stored as sparse overrides at three levels: the server (set by
// the administrator, the default for everyone), a household account and a
// profile. Each level only records what it changes; everything else follows
// the level above, and removing an override returns the item to its parent's
// setting. Access (allow / block) is a separate field only the administrator
// can set, at the server or household level; a blocked category or channel
// does not exist for the household at all.
package livelineup

import (
	"errors"
	"fmt"
	"strings"
)

// Scope types, from the widest to the narrowest.
const (
	ScopeServer  = "server"
	ScopeAccount = "account"
	ScopeProfile = "profile"
)

// Scope names one level of the lineup. ID is empty for the server scope.
type Scope struct {
	Type string `json:"type"`
	ID   string `json:"id,omitempty"`
}

// Valid reports whether the scope has a known type and the ID it needs.
func (s Scope) Valid() bool {
	switch s.Type {
	case ScopeServer:
		return s.ID == ""
	case ScopeAccount, ScopeProfile:
		return strings.TrimSpace(s.ID) != ""
	}
	return false
}

func (s Scope) String() string {
	if s.ID == "" {
		return s.Type
	}
	return s.Type + ":" + s.ID
}

// Access values. The empty string follows the level above.
const (
	AccessAllow = "allow"
	AccessBlock = "block"
)

// Channel sort modes for a category. The empty string follows the level above.
const (
	SortProvider = "provider"
	SortName     = "name"
	SortCustom   = "custom"
)

// Document is one level's overrides. Sources are keyed by the resolved Live
// TV source ID, categories by the provider's group name and channels by the
// provider-local channel ID (before any source prefix).
type Document struct {
	Sources map[string]*Source `json:"sources,omitempty"`
	// CategoryOrder is the display order of categories across all sources.
	// Categories it does not list follow in the order of the level above.
	CategoryOrder []CategoryRef `json:"categoryOrder,omitempty"`
}

// CategoryRef names a category of one source.
type CategoryRef struct {
	Source string `json:"source"`
	Name   string `json:"name"`
}

// Source holds one source's overrides. NewCategories and DefaultAccess are
// the level's base for that source: they apply to every category the level
// does not set itself, replacing what the levels above say about it.
type Source struct {
	NewCategories *bool                `json:"newCategories,omitempty"`
	DefaultAccess string               `json:"defaultAccess,omitempty"`
	Categories    map[string]*Category `json:"categories,omitempty"`
}

// Category holds one category's overrides and those of its channels.
type Category struct {
	Enabled  *bool               `json:"enabled,omitempty"`
	Access   string              `json:"access,omitempty"`
	Name     *string             `json:"name,omitempty"`
	Sort     string              `json:"sort,omitempty"`
	Order    []string            `json:"order,omitempty"` // channel IDs, for SortCustom
	Channels map[string]*Channel `json:"channels,omitempty"`
}

// Channel holds one channel's overrides.
type Channel struct {
	Enabled *bool   `json:"enabled,omitempty"`
	Access  string  `json:"access,omitempty"`
	Name    *string `json:"name,omitempty"`
}

// Limits on a stored document. They are far above any real lineup and only
// keep a hostile or broken client from storing unbounded data.
const (
	MaxNameLength      = 160
	maxKeyLength       = 512
	maxSources         = 200
	maxCategories      = 20000
	maxChannelEntries  = 300000
	maxOrderedChannels = 20000
)

// ErrInvalid marks a document that cannot be stored as sent.
var ErrInvalid = errors.New("invalid lineup")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

func (c *Channel) empty() bool {
	return c == nil || (c.Enabled == nil && c.Access == "" && c.Name == nil)
}

func (c *Category) empty() bool {
	return c == nil || (c.Enabled == nil && c.Access == "" && c.Name == nil && c.Sort == "" && len(c.Channels) == 0)
}

func (s *Source) empty() bool {
	return s == nil || (s.NewCategories == nil && s.DefaultAccess == "" && len(s.Categories) == 0)
}

// IsEmpty reports whether the document changes nothing.
func (d *Document) IsEmpty() bool {
	return d == nil || (len(d.Sources) == 0 && len(d.CategoryOrder) == 0)
}

// HasAccessRules reports whether the document allows or blocks anything.
func (d *Document) HasAccessRules() bool {
	if d == nil {
		return false
	}
	for _, source := range d.Sources {
		if source == nil {
			continue
		}
		if source.DefaultAccess != "" {
			return true
		}
		for _, category := range source.Categories {
			if category == nil {
				continue
			}
			if category.Access != "" {
				return true
			}
			for _, channel := range category.Channels {
				if channel != nil && channel.Access != "" {
					return true
				}
			}
		}
	}
	return false
}

// Clone returns a deep copy. A nil document clones to an empty one.
func (d *Document) Clone() *Document {
	out := &Document{}
	if d == nil {
		return out
	}
	if len(d.Sources) > 0 {
		out.Sources = make(map[string]*Source, len(d.Sources))
		for id, source := range d.Sources {
			if source != nil {
				out.Sources[id] = source.clone()
			}
		}
	}
	out.CategoryOrder = append([]CategoryRef(nil), d.CategoryOrder...)
	return out
}

func (s *Source) clone() *Source {
	out := &Source{NewCategories: clonePtr(s.NewCategories), DefaultAccess: s.DefaultAccess}
	if len(s.Categories) > 0 {
		out.Categories = make(map[string]*Category, len(s.Categories))
		for name, category := range s.Categories {
			if category != nil {
				out.Categories[name] = category.clone()
			}
		}
	}
	return out
}

func (c *Category) clone() *Category {
	out := &Category{
		Enabled: clonePtr(c.Enabled), Access: c.Access, Name: clonePtr(c.Name),
		Sort: c.Sort, Order: append([]string(nil), c.Order...),
	}
	if len(c.Channels) > 0 {
		out.Channels = make(map[string]*Channel, len(c.Channels))
		for id, channel := range c.Channels {
			if channel != nil {
				copy := Channel{Enabled: clonePtr(channel.Enabled), Access: channel.Access, Name: clonePtr(channel.Name)}
				out.Channels[id] = &copy
			}
		}
	}
	return out
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func normalizeAccess(value string) (string, error) {
	switch value {
	case "", AccessAllow, AccessBlock:
		return value, nil
	}
	return "", invalid("unknown access %q", value)
}

func normalizeName(name *string) (*string, error) {
	if name == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*name)
	if trimmed == "" {
		return nil, nil
	}
	if len(trimmed) > MaxNameLength {
		return nil, invalid("a name is longer than %d characters", MaxNameLength)
	}
	return &trimmed, nil
}

// Normalize validates the document and brings it to its stored form in
// place: names trimmed, unknown values rejected, entries that change nothing
// dropped. A profile document cannot carry access rules, so they are removed
// when profile is true.
func (d *Document) Normalize(profile bool) error {
	if d == nil {
		return nil
	}
	if len(d.Sources) > maxSources {
		return invalid("too many sources")
	}
	categories, channels := 0, 0
	for sourceID, source := range d.Sources {
		if source == nil || len(sourceID) > maxKeyLength {
			delete(d.Sources, sourceID)
			continue
		}
		access, err := normalizeAccess(source.DefaultAccess)
		if err != nil {
			return err
		}
		source.DefaultAccess = access
		for name, category := range source.Categories {
			if category == nil || len(name) > maxKeyLength {
				delete(source.Categories, name)
				continue
			}
			if category.Access, err = normalizeAccess(category.Access); err != nil {
				return err
			}
			if category.Name, err = normalizeName(category.Name); err != nil {
				return err
			}
			switch category.Sort {
			case "", SortProvider, SortName:
				category.Order = nil
			case SortCustom:
				if len(category.Order) > maxOrderedChannels {
					return invalid("too many ordered channels in %q", name)
				}
				category.Order = uniqueStrings(category.Order)
			default:
				return invalid("unknown sort %q", category.Sort)
			}
			for id, channel := range category.Channels {
				if channel == nil || len(id) > maxKeyLength {
					delete(category.Channels, id)
					continue
				}
				if channel.Access, err = normalizeAccess(channel.Access); err != nil {
					return err
				}
				if channel.Name, err = normalizeName(channel.Name); err != nil {
					return err
				}
				if profile {
					channel.Access = ""
				}
				if channel.empty() {
					delete(category.Channels, id)
				}
			}
			if len(category.Channels) == 0 {
				category.Channels = nil
			}
			if profile {
				category.Access = ""
			}
			if category.empty() {
				delete(source.Categories, name)
				continue
			}
			categories++
			channels += len(category.Channels)
		}
		if len(source.Categories) == 0 {
			source.Categories = nil
		}
		if profile {
			source.DefaultAccess = ""
		}
		if source.empty() {
			delete(d.Sources, sourceID)
		}
	}
	if categories > maxCategories || channels > maxChannelEntries {
		return invalid("too many entries")
	}
	if len(d.Sources) == 0 {
		d.Sources = nil
	}
	if len(d.CategoryOrder) > maxCategories {
		return invalid("too many ordered categories")
	}
	d.CategoryOrder = uniqueRefs(d.CategoryOrder)
	return nil
}

func uniqueStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if _, dup := seen[value]; dup || len(value) > maxKeyLength {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

func uniqueRefs(refs []CategoryRef) []CategoryRef {
	if len(refs) == 0 {
		return nil
	}
	seen := make(map[CategoryRef]struct{}, len(refs))
	out := make([]CategoryRef, 0, len(refs))
	for _, ref := range refs {
		if _, dup := seen[ref]; dup || len(ref.Source) > maxKeyLength || len(ref.Name) > maxKeyLength {
			continue
		}
		seen[ref] = struct{}{}
		out = append(out, ref)
	}
	return out
}

func (d *Document) source(id string, create bool) *Source {
	if d.Sources == nil {
		if !create {
			return nil
		}
		d.Sources = make(map[string]*Source)
	}
	source := d.Sources[id]
	if source == nil && create {
		source = &Source{}
		d.Sources[id] = source
	}
	return source
}

func (s *Source) category(name string, create bool) *Category {
	if s == nil {
		return nil
	}
	if s.Categories == nil {
		if !create {
			return nil
		}
		s.Categories = make(map[string]*Category)
	}
	category := s.Categories[name]
	if category == nil && create {
		category = &Category{}
		s.Categories[name] = category
	}
	return category
}

func (c *Category) channel(id string, create bool) *Channel {
	if c == nil {
		return nil
	}
	if c.Channels == nil {
		if !create {
			return nil
		}
		c.Channels = make(map[string]*Channel)
	}
	channel := c.Channels[id]
	if channel == nil && create {
		channel = &Channel{}
		c.Channels[id] = channel
	}
	return channel
}
