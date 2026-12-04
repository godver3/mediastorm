package livelineup

// Merge lays over on top of base and returns the combined document: what a
// level and everything above it say together. Resolving [server, account,
// profile] is Merge folded over the three, so a merged document can stand in
// for any number of ancestors.
//
// A level's base for a source (NewCategories, DefaultAccess) replaces what
// the levels above say about the categories that level does not set itself.
func Merge(base, over *Document) *Document {
	out := base.Clone()
	if over == nil {
		return out
	}
	for id, overSource := range over.Sources {
		if overSource == nil {
			continue
		}
		source := out.source(id, true)
		if overSource.NewCategories != nil {
			source.NewCategories = clonePtr(overSource.NewCategories)
			for _, category := range source.Categories {
				category.Enabled = nil
			}
		}
		if overSource.DefaultAccess != "" {
			source.DefaultAccess = overSource.DefaultAccess
			for _, category := range source.Categories {
				category.Access = ""
			}
		}
		for name, overCategory := range overSource.Categories {
			if overCategory == nil {
				continue
			}
			category := source.category(name, true)
			if overCategory.Enabled != nil {
				category.Enabled = clonePtr(overCategory.Enabled)
			}
			if overCategory.Access != "" {
				category.Access = overCategory.Access
			}
			if overCategory.Name != nil {
				category.Name = clonePtr(overCategory.Name)
			}
			if overCategory.Sort != "" {
				category.Sort = overCategory.Sort
				category.Order = append([]string(nil), overCategory.Order...)
			}
			for channelID, overChannel := range overCategory.Channels {
				if overChannel == nil {
					continue
				}
				channel := category.channel(channelID, true)
				if overChannel.Enabled != nil {
					channel.Enabled = clonePtr(overChannel.Enabled)
				}
				if overChannel.Access != "" {
					channel.Access = overChannel.Access
				}
				if overChannel.Name != nil {
					channel.Name = clonePtr(overChannel.Name)
				}
			}
		}
	}
	if len(over.CategoryOrder) > 0 {
		out.CategoryOrder = foldOrder(over.CategoryOrder, out.CategoryOrder)
	}
	return out
}

// MergeChain merges documents from the widest level to the narrowest. Nil
// documents are skipped.
func MergeChain(docs ...*Document) *Document {
	var out *Document
	for _, doc := range docs {
		if doc == nil {
			continue
		}
		out = Merge(out, doc)
	}
	if out == nil {
		out = &Document{}
	}
	return out
}

// foldOrder puts first's categories first and keeps the rest in their order.
func foldOrder(first, rest []CategoryRef) []CategoryRef {
	out := make([]CategoryRef, 0, len(first)+len(rest))
	seen := make(map[CategoryRef]struct{}, len(first))
	for _, ref := range first {
		if _, dup := seen[ref]; !dup {
			seen[ref] = struct{}{}
			out = append(out, ref)
		}
	}
	for _, ref := range rest {
		if _, dup := seen[ref]; !dup {
			seen[ref] = struct{}{}
			out = append(out, ref)
		}
	}
	return out
}

// CategoryBlocked reports whether a merged document blocks the category.
func (d *Document) CategoryBlocked(sourceID, name string) bool {
	if d == nil {
		return false
	}
	source := d.Sources[sourceID]
	if source == nil {
		return false
	}
	if category := source.Categories[name]; category != nil && category.Access != "" {
		return category.Access == AccessBlock
	}
	return source.DefaultAccess == AccessBlock
}

// ChannelBlocked reports whether a merged document blocks the channel, either
// itself or through its category.
func (d *Document) ChannelBlocked(sourceID, categoryName, channelID string) bool {
	if d.CategoryBlocked(sourceID, categoryName) {
		return true
	}
	if d == nil || d.Sources[sourceID] == nil {
		return false
	}
	category := d.Sources[sourceID].Categories[categoryName]
	if category == nil {
		return false
	}
	channel := category.Channels[channelID]
	return channel != nil && channel.Access == AccessBlock
}

// Restrict returns the part of doc a household may see: no access rules, and
// nothing about sources it cannot use or categories and channels that access
// (the merged server and household documents) blocks for it.
func Restrict(doc, access *Document, sourceAllowed func(sourceID string) bool) *Document {
	out := &Document{}
	if doc == nil {
		return out
	}
	for sourceID, source := range doc.Sources {
		if source == nil || !sourceAllowed(sourceID) {
			continue
		}
		restricted := &Source{NewCategories: clonePtr(source.NewCategories)}
		for name, category := range source.Categories {
			if category == nil || access.CategoryBlocked(sourceID, name) {
				continue
			}
			copy := &Category{Enabled: clonePtr(category.Enabled), Name: clonePtr(category.Name), Sort: category.Sort}
			for _, channelID := range category.Order {
				if !access.ChannelBlocked(sourceID, name, channelID) {
					copy.Order = append(copy.Order, channelID)
				}
			}
			for channelID, channel := range category.Channels {
				if channel == nil || access.ChannelBlocked(sourceID, name, channelID) {
					continue
				}
				entry := &Channel{Enabled: clonePtr(channel.Enabled), Name: clonePtr(channel.Name)}
				if !entry.empty() {
					copy.channel(channelID, true)
					copy.Channels[channelID] = entry
				}
			}
			if !copy.empty() {
				restricted.category(name, true)
				restricted.Categories[name] = copy
			}
		}
		if !restricted.empty() {
			out.source(sourceID, true)
			out.Sources[sourceID] = restricted
		}
	}
	for _, ref := range doc.CategoryOrder {
		if sourceAllowed(ref.Source) && !access.CategoryBlocked(ref.Source, ref.Name) {
			out.CategoryOrder = append(out.CategoryOrder, ref)
		}
	}
	return out
}

// Readmit returns what to store when a household saves incoming over stored.
// The household edited the Restrict view, so everything that view left out
// (access rules, and the entries of sources, categories and channels it
// cannot see) is kept from stored; the rest is taken from incoming.
func Readmit(stored, incoming, access *Document, sourceAllowed func(sourceID string) bool) *Document {
	out := stored.Clone()
	if incoming == nil {
		incoming = &Document{}
	}
	sourceIDs := make(map[string]struct{}, len(out.Sources)+len(incoming.Sources))
	for id := range out.Sources {
		sourceIDs[id] = struct{}{}
	}
	for id := range incoming.Sources {
		sourceIDs[id] = struct{}{}
	}
	for sourceID := range sourceIDs {
		if !sourceAllowed(sourceID) {
			continue
		}
		from := incoming.Sources[sourceID]
		if from == nil {
			from = &Source{}
		}
		source := out.source(sourceID, true)
		source.NewCategories = clonePtr(from.NewCategories)
		names := make(map[string]struct{}, len(source.Categories)+len(from.Categories))
		for name := range source.Categories {
			names[name] = struct{}{}
		}
		for name := range from.Categories {
			names[name] = struct{}{}
		}
		for name := range names {
			if access.CategoryBlocked(sourceID, name) {
				continue
			}
			fromCategory := from.Categories[name]
			if fromCategory == nil {
				fromCategory = &Category{}
			}
			category := source.category(name, true)
			var hiddenOrder []string
			for _, channelID := range category.Order {
				if access.ChannelBlocked(sourceID, name, channelID) {
					hiddenOrder = append(hiddenOrder, channelID)
				}
			}
			category.Enabled = clonePtr(fromCategory.Enabled)
			category.Name = clonePtr(fromCategory.Name)
			category.Sort = fromCategory.Sort
			category.Order = nil
			if fromCategory.Sort == SortCustom {
				category.Order = append(append([]string(nil), fromCategory.Order...), hiddenOrder...)
			}
			channelIDs := make(map[string]struct{}, len(category.Channels)+len(fromCategory.Channels))
			for id := range category.Channels {
				channelIDs[id] = struct{}{}
			}
			for id := range fromCategory.Channels {
				channelIDs[id] = struct{}{}
			}
			for channelID := range channelIDs {
				if access.ChannelBlocked(sourceID, name, channelID) {
					continue
				}
				fromChannel := fromCategory.Channels[channelID]
				if fromChannel == nil {
					fromChannel = &Channel{}
				}
				channel := category.channel(channelID, true)
				channel.Enabled = clonePtr(fromChannel.Enabled)
				channel.Name = clonePtr(fromChannel.Name)
			}
		}
	}
	var order []CategoryRef
	if len(incoming.CategoryOrder) > 0 {
		visible := func(ref CategoryRef) bool {
			return sourceAllowed(ref.Source) && !access.CategoryBlocked(ref.Source, ref.Name)
		}
		for _, ref := range incoming.CategoryOrder {
			if visible(ref) {
				order = append(order, ref)
			}
		}
		for _, ref := range stored.Clone().CategoryOrder {
			if !visible(ref) {
				order = append(order, ref)
			}
		}
	}
	out.CategoryOrder = order
	return out
}
