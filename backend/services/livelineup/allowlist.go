package livelineup

// The three helpers below express a retired per-source category allow-list
// ("only these categories") as lineup overrides. Each is safe to repeat and
// never loosens what the document already says.

// AllowOnly makes the document block every category of a source except the
// named ones. Categories the document already blocks stay blocked.
func (d *Document) AllowOnly(sourceID string, categories []string) {
	source := d.source(sourceID, true)
	listed := make(map[string]bool, len(categories))
	for _, name := range categories {
		listed[name] = true
	}
	if source.DefaultAccess != AccessBlock {
		source.DefaultAccess = AccessBlock
		for _, name := range categories {
			if category := source.category(name, true); category.Access == "" {
				category.Access = AccessAllow
			}
		}
	}
	for name, category := range source.Categories {
		if category != nil && category.Access == AccessAllow && !listed[name] {
			category.Access = ""
		}
	}
}

// ShowOnly makes the document hide every category of a source except the
// named ones: a preference, which a level below can change. Categories the
// document already hides stay hidden.
func (d *Document) ShowOnly(sourceID string, categories []string) {
	source := d.source(sourceID, true)
	listed := make(map[string]bool, len(categories))
	for _, name := range categories {
		listed[name] = true
	}
	shown, hidden := true, false
	if source.NewCategories == nil || *source.NewCategories {
		source.NewCategories = &hidden
		for _, name := range categories {
			if category := source.category(name, true); category.Enabled == nil {
				category.Enabled = &shown
			}
		}
	}
	for name, category := range source.Categories {
		if category != nil && category.Enabled != nil && *category.Enabled && !listed[name] {
			category.Enabled = nil
		}
	}
}

// AllowHidden lets a household use the named categories of a source without
// showing them: for a profile that shows them itself while the rest of its
// household does not.
func (d *Document) AllowHidden(sourceID string, categories []string) {
	source := d.source(sourceID, true)
	hidden := false
	for _, name := range categories {
		category := source.category(name, true)
		if category.Access == "" {
			category.Access = AccessAllow
		}
		if category.Enabled == nil {
			category.Enabled = &hidden
		}
	}
}

// CategoriesOnly reports whether the lineup does nothing to this source
// beyond removing whole categories: no names, no order, no channel rules. A
// channel list fetched one category at a time can then be filtered as is.
func (s *SourceView) CategoriesOnly() bool {
	if s == nil {
		return true
	}
	for _, category := range s.source.Categories {
		if category == nil {
			continue
		}
		if len(category.Channels) > 0 {
			return false
		}
		if s.mode == ModeFull && (category.Name != nil || category.Sort != "") {
			return false
		}
	}
	return true
}
