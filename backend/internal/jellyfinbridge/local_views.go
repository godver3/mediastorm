package jellyfinbridge

import (
	"context"
	"novastream/internal/jellyfinbridge/dto"
)

// localViewChildren lists a library's movies or shows.
func (s *Server) localViewChildren(ctx context.Context, p *principal, u *userState, libraryID string) []dto.BaseItemDto {
	var libType string
	for _, lib := range s.localLibraries(ctx, p) {
		if lib.ID == libraryID {
			libType = lib.Type
		}
	}
	if libType == "" {
		return nil
	}
	var out []dto.BaseItemDto
	for _, g := range s.localLibraryGroups(ctx, p, libraryID) {
		if libType == "show" {
			out = append(out, s.localSeriesItem(u, libraryID, g, p.onePerEpisode))
			continue
		}
		if item, ok := s.localMovieItem(u, libraryID, g); ok {
			out = append(out, item)
		}
	}
	return out
}

func localViewDefs(libs []localLibrary) []viewDef {
	defs := make([]viewDef, 0, len(libs))
	for _, lib := range libs {
		ct := dto.CollectionMovies
		if lib.Type == "show" {
			ct = dto.CollectionTVShows
		}
		defs = append(defs, viewDef{Key: localViewPrefix + lib.ID, Name: lib.Name, CollectionType: ct, Type: dto.KindCollectionFolder})
	}
	return defs
}

// localItemByRef rebuilds a local movie/episode/series/season item.
func (s *Server) localItemByRef(ctx context.Context, p *principal, u *userState, ref itemRef) (dto.BaseItemDto, bool) {
	libraryID := ref.Ctx.Extra
	switch ref.Kind {
	case refLocalSeries:
		if g, ok := s.findLocalGroup(ctx, p, libraryID, ref.Ctx.ViewKey); ok {
			return s.localSeriesItem(u, libraryID, g, p.onePerEpisode), true
		}
	case refLocalSeason:
		if g, ok := s.findLocalGroup(ctx, p, libraryID, ref.Ctx.ViewKey); ok {
			for _, item := range s.localSeasonItems(u, libraryID, g, p.onePerEpisode) {
				if item.IndexNumber != nil && *item.IndexNumber == ref.Ctx.Season {
					return item, true
				}
			}
		}
	case refLocal:
		_, part := localPart(ref.Source)
		groups := s.localLibraryGroups(ctx, p, libraryID)
		for _, g := range groups {
			if ref.Ctx.ViewKey != "" { // episode
				if g.ID != ref.Ctx.ViewKey {
					continue
				}
				for _, item := range s.localEpisodeItems(u, libraryID, g, ref.Ctx.Season, p.onePerEpisode || part > 0) {
					if item.ID == deriveID(refLocal, ref.Source) {
						return item, true
					}
				}
				continue
			}
			if len(g.Items) > 0 && g.Items[0].ID == ref.Source {
				return s.localMovieItem(u, libraryID, g)
			}
		}
	}
	return dto.BaseItemDto{}, false
}

// --- playback ----------------------------------------------------------------
