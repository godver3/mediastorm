package plexbridge

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/image/draw"

	_ "golang.org/x/image/webp" // artwork may come as WebP
)

// Pictures: every path metadata names, and the photo transcoder that apps use
// to get them in the size they show.

var imageTypes = map[string]string{"thumb": "primary", "poster": "primary", "art": "backdrop/0", "squareArt": "backdrop/0", "clearLogo": "logo", "banner": "backdrop/0"}

// pictureWidths are the sizes fetched from the core, which keeps each on disk;
// apps ask for every width a screen can have.
var pictureWidths = []int{240, 480, 780, 1280, 1920}

// fetchImage loads the picture a path of ours names, at least width wide if
// it is that large (0: as it is).
func (s *Server) fetchImage(r *http.Request, path string, width int) (*httptest.ResponseRecorder, bool) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) == 5 && parts[0] == "livetv" && parts[1] == "logos" {
		logo, ok := s.logoPath(parts[2], parts[3], parts[4])
		if !ok {
			return nil, false
		}
		parts = strings.Split(strings.Trim(logo, "/"), "/")
	}
	if len(parts) >= 4 && parts[0] == "library" && parts[1] == "metadata" {
		guid, ok := s.guid(parts[2])
		kind := imageTypes[parts[3]]
		if !ok || kind == "" {
			return nil, false
		}
		q := url.Values{}
		for _, step := range pictureWidths {
			if width > 0 && width <= step {
				q.Set("maxWidth", strconv.Itoa(step))
				break
			}
		}
		get := r.Clone(r.Context())
		get.Method = http.MethodGet
		get.Header = http.Header{}
		for _, try := range []string{kind, "thumb"} {
			rec := httptest.NewRecorder()
			s.deps.Core.ServeAs(rec, s.coreRequest(get, http.MethodGet, "/items/"+guid+"/images/"+try, q, nil), who(r))
			if rec.Code == http.StatusOK && rec.Body.Len() > 0 {
				return rec, true
			}
			if parts[3] != "thumb" {
				break
			}
		}
		return nil, false
	}
	if len(parts) == 3 && parts[0] == ":" && parts[1] == "resources" {
		return placeholder(parts[2]), true
	}
	if len(parts) >= 4 && parts[0] == "library" && parts[1] == "sections" && parts[3] == "composite" {
		return placeholder("composite.png"), true
	}
	return nil, false
}

func sendImage(w http.ResponseWriter, r *http.Request, rec *httptest.ResponseRecorder) {
	body := rec.Body.Bytes()
	kind := rec.Header().Get("Content-Type")
	if kind == "" {
		kind = http.DetectContentType(body)
	}
	h := w.Header()
	h.Set("Content-Type", kind)
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("Cache-Control", "public, max-age=2592000") // a new picture has a new path
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func (s *Server) handleImage(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.fetchImage(r, r.URL.Path, 0)
	if !ok {
		fail(w, http.StatusNotFound)
		return
	}
	sendImage(w, r, rec)
}

const maxPicture = 4096

// handlePhoto scales a picture: into the box, or with minSize=1 so that it
// covers the box. The url parameter must name a picture of this server.
func (s *Server) handlePhoto(w http.ResponseWriter, r *http.Request) {
	src, err := url.Parse(param(r, "url"))
	if err != nil || src.Path == "" {
		fail(w, http.StatusBadRequest)
		return
	}
	width, height := intParam(r, "width", 0), intParam(r, "height", 0)
	if width < 0 || height < 0 || width > maxPicture || height > maxPicture {
		fail(w, http.StatusBadRequest)
		return
	}
	// A cover may need more width than asked for: what the height takes.
	rec, ok := s.fetchImage(r, src.Path, max(width, height*16/9))
	if !ok {
		fail(w, http.StatusNotFound)
		return
	}
	cfg, kind, err := image.DecodeConfig(bytes.NewReader(rec.Body.Bytes()))
	if err != nil || width == 0 && height == 0 || cfg.Width*cfg.Height > 64<<20 {
		sendImage(w, r, rec) // as it is: a format we cannot scale
		return
	}
	tw, th := fit(cfg.Width, cfg.Height, width, height, flag(r, "minSize"), flag(r, "upscale"))
	if tw == cfg.Width && th == cfg.Height && param(r, "format") == "" {
		sendImage(w, r, rec)
		return
	}
	img, _, err := image.Decode(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		sendImage(w, r, rec)
		return
	}
	out := image.NewRGBA(image.Rect(0, 0, tw, th))
	draw.ApproxBiLinear.Scale(out, out.Bounds(), img, img.Bounds(), draw.Src, nil)
	res := httptest.NewRecorder()
	if format := param(r, "format"); format == "png" || format == "" && kind == "png" {
		err = png.Encode(res.Body, out)
		res.Header().Set("Content-Type", "image/png")
	} else {
		quality := intParam(r, "quality", 90)
		err = jpeg.Encode(res.Body, out, &jpeg.Options{Quality: min(max(quality, 20), 95)})
		res.Header().Set("Content-Type", "image/jpeg")
	}
	if err != nil {
		sendImage(w, r, rec)
		return
	}
	sendImage(w, r, res)
}

// handleBlurColors names the four colours the apps paint a page's background
// with, one for each corner of the picture: each quarter averaged and
// darkened, so that white text on top of it stays readable.
func (s *Server) handleBlurColors(w http.ResponseWriter, r *http.Request) {
	src, err := url.Parse(param(r, "url"))
	if err != nil || src.Path == "" {
		fail(w, http.StatusBadRequest)
		return
	}
	rec, ok := s.fetchImage(r, src.Path, pictureWidths[0])
	if !ok {
		fail(w, http.StatusNotFound)
		return
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(rec.Body.Bytes()))
	if err != nil || cfg.Width*cfg.Height > 64<<20 {
		fail(w, http.StatusNotFound)
		return
	}
	img, _, err := image.Decode(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		fail(w, http.StatusNotFound)
		return
	}
	const side = 32
	small := image.NewRGBA(image.Rect(0, 0, side, side))
	draw.ApproxBiLinear.Scale(small, small.Bounds(), img, img.Bounds(), draw.Src, nil)
	corner := func(x0, y0 int) string {
		var sum [3]int
		for y := y0; y < y0+side/2; y++ {
			for x := x0; x < x0+side/2; x++ {
				c := small.RGBAAt(x, y)
				sum[0], sum[1], sum[2] = sum[0]+int(c.R), sum[1]+int(c.G), sum[2]+int(c.B)
			}
		}
		const n, dark = side * side / 4, 3 // a third of the average
		return fmt.Sprintf("%02x%02x%02x", sum[0]/n/dark, sum[1]/n/dark, sum[2]/n/dark)
	}
	colors := el("UltraBlurColors").set("topLeft", corner(0, 0)).set("topRight", corner(side/2, 0)).
		set("bottomRight", corner(side/2, side/2)).set("bottomLeft", corner(0, side/2))
	reply(w, r, container().set("size", 1).add(colors))
}

// fit computes the size of a w x h picture for a box.
func fit(w, h, boxW, boxH int, cover, upscale bool) (int, int) {
	fx, fy := float64(boxW)/float64(w), float64(boxH)/float64(h)
	f := min(fx, fy)
	switch {
	case boxW == 0:
		f = fy
	case boxH == 0:
		f = fx
	case cover:
		f = max(fx, fy)
	}
	if f > 1 && !upscale {
		f = 1
	}
	// A wide logo that shall cover a tall box would grow without end.
	f = min(f, maxPicture/float64(max(w, h)))
	return max(int(float64(w)*f+0.5), 1), max(int(float64(h)*f+0.5), 1)
}

// placeholder draws the server's stock pictures: a quiet gradient, wide for
// fan art, square for icons.
func placeholder(name string) *httptest.ResponseRecorder {
	w, h := 256, 256
	if strings.Contains(name, "fanart") {
		w, h = 1280, 720
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		c := color.RGBA{uint8(32 + 24*y/h), uint8(36 + 28*y/h), uint8(48 + 40*y/h), 255}
		for x := range w {
			img.SetRGBA(x, y, c)
		}
	}
	rec := httptest.NewRecorder()
	if strings.HasSuffix(name, ".jpg") {
		rec.Header().Set("Content-Type", "image/jpeg")
		_ = jpeg.Encode(rec.Body, img, nil)
	} else {
		rec.Header().Set("Content-Type", "image/png")
		_ = png.Encode(rec.Body, img)
	}
	return rec
}
