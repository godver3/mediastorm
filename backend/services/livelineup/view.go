package livelineup

// Mode selects how much of a lineup a View applies.
type Mode int

const (
	// ModeFull is what a profile sees: blocked and hidden items removed,
	// names and order applied.
	ModeFull Mode = iota
	// ModeAccess only removes what the profile may not use. Permission
	// checks use it, so a channel a household merely hid can still be
	// recorded or tuned.
	ModeAccess
)

// View is a merged lineup compiled for applying to channel lists. A nil View
// changes nothing.
type View struct {
	mode    Mode
	doc     *Document
	sources map[string]*SourceView
	rank    map[string]int
}

// Compile prepares a merged document for use. It returns nil when the
// document has no effect in the given mode.
func Compile(doc *Document, mode Mode) *View {
	if doc.IsEmpty() {
		return nil
	}
	view := &View{mode: mode, doc: doc, sources: make(map[string]*SourceView, len(doc.Sources))}
	for id, source := range doc.Sources {
		if source == nil || source.empty() {
			continue
		}
		if mode == ModeAccess && !sourceHasAccessRules(source) {
			continue
		}
		view.sources[id] = &SourceView{mode: mode, source: source}
	}
	if mode == ModeFull && len(doc.CategoryOrder) > 0 {
		view.rank = make(map[string]int, len(doc.CategoryOrder))
		for index, ref := range doc.CategoryOrder {
			display := ref.Name
			if source := doc.Sources[ref.Source]; source != nil {
				if category := source.Categories[ref.Name]; category != nil && category.Name != nil {
					display = *category.Name
				}
			}
			// Categories renamed to the same name are one category to the
			// apps; it sits where the first of them is ordered.
			if _, seen := view.rank[display]; !seen {
				view.rank[display] = index
			}
		}
	}
	if len(view.sources) == 0 && view.rank == nil {
		return nil
	}
	return view
}

func sourceHasAccessRules(source *Source) bool {
	doc := Document{Sources: map[string]*Source{"": source}}
	return doc.HasAccessRules()
}

// Source returns the view of one source, or nil when the lineup leaves that
// source's channels as the provider lists them.
func (v *View) Source(id string) *SourceView {
	if v == nil {
		return nil
	}
	return v.sources[id]
}

// Ordered reports whether the lineup sets a category order.
func (v *View) Ordered() bool {
	return v != nil && v.rank != nil
}

// Rank is the position of a category (by the name the apps show) in the
// lineup's order. Categories the order does not list share the last rank, so
// a stable sort keeps them in provider order after the listed ones.
func (v *View) Rank(displayName string) int {
	if v == nil || v.rank == nil {
		return 0
	}
	if rank, ok := v.rank[displayName]; ok {
		return rank
	}
	return len(v.rank)
}

// SourceView resolves categories and channels of one source.
type SourceView struct {
	mode   Mode
	source *Source
}

// CategoryView is the resolved state of one category.
type CategoryView struct {
	// Visible is false when the category is blocked, or (in ModeFull) hidden.
	Visible bool
	// Name is the name the apps show.
	Name string
	// Sort is SortName or SortCustom when the channels are reordered.
	Sort  string
	Order []string

	mode     Mode
	channels map[string]*Channel
}

// Category resolves the category the provider calls group.
func (s *SourceView) Category(group string) CategoryView {
	if s == nil {
		return CategoryView{Visible: true, Name: group}
	}
	view := CategoryView{Visible: true, Name: group, mode: s.mode}
	category := s.source.Categories[group]
	access := s.source.DefaultAccess
	if category != nil && category.Access != "" {
		access = category.Access
	}
	if access == AccessBlock {
		view.Visible = false
		return view
	}
	if category != nil {
		view.channels = category.Channels
	}
	if s.mode == ModeAccess {
		return view
	}
	enabled := true
	if s.source.NewCategories != nil {
		enabled = *s.source.NewCategories
	}
	if category != nil && category.Enabled != nil {
		enabled = *category.Enabled
	}
	if !enabled {
		view.Visible = false
		return view
	}
	if category != nil {
		if category.Name != nil {
			view.Name = *category.Name
		}
		if category.Sort == SortName || category.Sort == SortCustom {
			view.Sort = category.Sort
			view.Order = category.Order
		}
	}
	return view
}

// Channel resolves one channel of the category: whether it is visible and,
// when the lineup renames it, its new name (otherwise "").
func (c CategoryView) Channel(id string) (visible bool, name string) {
	if !c.Visible {
		return false, ""
	}
	channel := c.channels[id]
	if channel == nil {
		return true, ""
	}
	if channel.Access == AccessBlock {
		return false, ""
	}
	if c.mode == ModeAccess {
		return true, ""
	}
	if channel.Enabled != nil && !*channel.Enabled {
		return false, ""
	}
	if channel.Name != nil {
		return true, *channel.Name
	}
	return true, ""
}

// HasChannelRules reports whether any channel of the category is overridden.
func (c CategoryView) HasChannelRules() bool {
	return len(c.channels) > 0
}
