package jellyfinbridge

import (
	"context"
	"net"
	"strings"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

// listItems returns the BoxSet folders for the profile's custom lists.
func (s *Server) listFolders(profile models.User) []dto.BaseItemDto {
	if s.deps.CustomLists == nil {
		return nil
	}
	lists, err := s.deps.CustomLists.ListLists(profile.ID)
	if err != nil {
		return nil
	}
	_, editable := s.listEditor()
	out := make([]dto.BaseItemDto, 0, len(lists))
	for _, list := range lists {
		items, _ := s.deps.CustomLists.ListItems(profile.ID, list.ID)
		poster := ""
		for _, wi := range items {
			if wi.PosterURL != "" {
				poster = wi.PosterURL
				break
			}
		}
		// This ref is profile-scoped; changes to the list's cover are safe to
		// replace and must match the image tag returned below.
		id := s.ids.putTrusted(refList, profile.ID+":"+list.ID, refContext{Name: list.Name, ProfileID: profile.ID, Extra: list.ID, Poster: poster})
		item := dto.BaseItemDto{
			Name:                    list.Name,
			ServerID:                s.serverID,
			ID:                      id,
			Type:                    dto.KindBoxSet,
			IsFolder:                boolPtr(true),
			MediaType:               dto.MediaTypeUnknown,
			LocationType:            dto.LocationFileSystem,
			ChildCount:              intPtr(len(items)),
			DisplayPreferencesID:    id,
			SortName:                sortName(list.Name),
			PlayAccess:              "Full",
			UserData:                &dto.UserItemData{Key: id, ItemID: id},
			PrimaryImageAspectRatio: floatPtr(2.0 / 3.0),
			CanDelete:               boolPtr(editable),
		}
		if poster != "" {
			item.ImageTags = map[string]string{dto.ImagePrimary: imageTag(poster)}
		}
		out = append(out, item)
	}
	return out
}

func (s *Server) listTitles(profile models.User, listID string) []titleInfo {
	if s.deps.CustomLists == nil {
		return nil
	}
	items, err := s.deps.CustomLists.ListItems(profile.ID, listID)
	if err != nil {
		return nil
	}
	out := make([]titleInfo, 0, len(items))
	for _, wi := range items {
		out = append(out, titleFromWatchlist(wi))
	}
	return s.filterForProfile(context.Background(), profile, out)
}

// kidsAllowsRef applies kids-profile restrictions to an item reached by ID.
// Curated (content_list) profiles may only open curated titles; rating
// profiles may only open titles within their limits. Episodes and seasons
// follow their series.
func (s *Server) kidsAllowsRef(ctx context.Context, profile models.User, ref itemRef) bool {
	if !profile.IsKidsProfile {
		return true
	}
	var t titleInfo
	switch ref.Kind {
	case refMovie, refSeries:
		t = titleFromRef(ref)
	case refSeason, refEpisode:
		t = seriesInfoFromSeasonRef(ref)
	case refChannel, refProgram:
		return false // no Live TV for kids profiles
	default:
		return true // views, lists, local files are scoped by their own checks
	}
	if isCuratedKidsProfile(profile) {
		key := t.key()
		for _, view := range []string{viewMovies, viewShows} {
			for _, c := range s.viewTitles(ctx, profile, view) {
				if c.key() == key {
					return true
				}
			}
		}
		return false
	}
	return len(s.filterForProfile(ctx, profile, []titleInfo{t})) == 1
}

func isLoopbackHost(host string) bool {
	host = strings.TrimSpace(host)
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}
