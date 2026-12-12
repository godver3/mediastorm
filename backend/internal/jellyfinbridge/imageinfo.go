package jellyfinbridge

import (
	"net/http"
	"strings"

	"novastream/internal/jellyfinbridge/dto"
)

// imageSource picks the source URL for an image type and index: backdrop 0
// is the title's backdrop, 1 and up its further backdrops.
func imageSource(ref itemRef, imageType string, index int) string {
	if imageType == "backdrop" && index > 0 {
		if ref.Ctx.Backdrop == "" || index > len(ref.Ctx.Backdrops) {
			return ""
		}
		return ref.Ctx.Backdrops[index-1]
	}
	return imageURLFor(ref, imageType)
}

// notModified sets the ETag of an artwork response and answers a matching
// If-None-Match with 304.
func notModified(w http.ResponseWriter, r *http.Request, source string) bool {
	etag := `"` + imageTag(source+"\x00"+r.URL.RawQuery) + `"`
	w.Header().Set("ETag", etag)
	for _, candidate := range strings.Split(r.Header.Get("If-None-Match"), ",") {
		candidate = strings.TrimPrefix(strings.TrimSpace(candidate), "W/")
		if candidate == etag || candidate == "*" {
			w.WriteHeader(http.StatusNotModified)
			return true
		}
	}
	return false
}

// imageInfo is Jellyfin's ImageInfo. Sizes are unknown without fetching the
// image, so they are 0 as for a Jellyfin image without stored dimensions.
type imageInfo struct {
	ImageType  string
	ImageIndex *int `json:"ImageIndex"`
	ImageTag   string
	Path       string // not exposed: the bridge has no files
	Height     int
	Width      int
	Size       int64
}

// handleItemImages serves /Items/{id}/Images: the item's artwork as the
// image endpoint serves it.
func (s *Server) handleItemImages(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	ref, ok := s.ids.get(pathVar(r, "id"))
	if !ok || !s.kidsAllowsRef(r.Context(), p.Profile, ref) {
		writeError(w, http.StatusNotFound, "Item not found")
		return
	}
	ref = s.imageRef(ref)
	out := []imageInfo{}
	add := func(imageType string, index *int, source string) {
		if source != "" {
			out = append(out, imageInfo{ImageType: imageType, ImageIndex: index, ImageTag: imageTag(source)})
		}
	}
	add(dto.ImagePrimary, nil, imageURLFor(ref, "primary"))
	add(dto.ImageLogo, nil, imageURLFor(ref, "logo"))
	add(dto.ImageThumb, nil, imageURLFor(ref, "thumb"))
	if backdrop := imageURLFor(ref, "backdrop"); backdrop != "" {
		add("Backdrop", intPtr(0), backdrop)
		if ref.Ctx.Backdrop != "" {
			for i, extra := range ref.Ctx.Backdrops {
				add("Backdrop", intPtr(i+1), extra)
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}
