package hlsrelay

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// StartNormalized is Start for an input whose MPEG-TS segments are rewritten to one stream layout
// per media playlist (tsLayout). AES-128 segments are decrypted here to be rewritten, so their
// playlists list them unencrypted. Playlists the rewrite cannot handle (byte ranges, fMP4,
// SAMPLE-AES) are relayed as Start relays them.
func StartNormalized(ctx context.Context, upstream string, headers http.Header, client *http.Client) (*Relay, error) {
	relay, err := Start(ctx, upstream, headers, client)
	if err != nil {
		return nil, err
	}
	relay.layout = true
	return relay, nil
}

const layoutSegmentLimit = 64 << 20

// layoutPlaylistEligible reports whether a media playlist's segments can be rewritten: whole TS
// segments, clear or AES-128.
func layoutPlaylistEligible(lines []string) bool {
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "#EXT-X-STREAM-INF"), strings.HasPrefix(trimmed, "#EXT-X-BYTERANGE"),
			strings.HasPrefix(trimmed, "#EXT-X-MAP"), strings.HasPrefix(trimmed, "#EXT-X-PART:"):
			return false
		case strings.HasPrefix(trimmed, "#EXT-X-KEY:"):
			method := methodAttribute.FindStringSubmatch(strings.TrimPrefix(trimmed, "#EXT-X-KEY:"))
			if len(method) != 2 || (method[1] != "NONE" && method[1] != "AES-128") {
				return false
			}
		}
	}
	return true
}

var ivAttribute = regexp.MustCompile(`(?:^|,)IV=0[xX]([0-9a-fA-F]{1,32})`)

// rewriteLayoutPlaylist relays a media playlist's segments as layout resources: each carries its
// AES-128 key and IV (the explicit one, else the media sequence number), and the key tags become
// METHOD=NONE since the relay serves the segments decrypted.
func (p *Relay) rewriteLayoutPlaylist(lines []string, base *url.URL, only tsKind) (string, error) {
	sequence := 0
	keyURL, iv := "", ""
	// Each segment's discontinuity group and wall-clock start (ms; 0: unknown), which anchor its
	// timestamps (tsLayout.normalize).
	discontinuity := 0
	var programTime, duration int64
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "":
		case strings.HasPrefix(trimmed, "#EXT-X-DISCONTINUITY-SEQUENCE:"):
			if n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(trimmed, "#EXT-X-DISCONTINUITY-SEQUENCE:"))); err == nil {
				discontinuity = n
			}
		case trimmed == "#EXT-X-DISCONTINUITY":
			discontinuity++
		case strings.HasPrefix(trimmed, "#EXT-X-PROGRAM-DATE-TIME:"):
			if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(strings.TrimPrefix(trimmed, "#EXT-X-PROGRAM-DATE-TIME:"))); err == nil {
				programTime = t.UnixMilli()
			}
		case strings.HasPrefix(trimmed, "#EXTINF:"):
			value, _, _ := strings.Cut(strings.TrimPrefix(trimmed, "#EXTINF:"), ",")
			seconds, _ := strconv.ParseFloat(strings.TrimSpace(value), 64)
			duration = int64(seconds * 1000)
		case strings.HasPrefix(trimmed, "#EXT-X-MEDIA-SEQUENCE:"):
			if n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(trimmed, "#EXT-X-MEDIA-SEQUENCE:"))); err == nil {
				sequence = n
			}
		case strings.HasPrefix(trimmed, "#EXT-X-KEY:"):
			attrs := strings.TrimPrefix(trimmed, "#EXT-X-KEY:")
			keyURL, iv = "", ""
			if method := methodAttribute.FindStringSubmatch(attrs); len(method) == 2 && method[1] == "AES-128" {
				uri := uriAttribute.FindStringSubmatch(attrs)
				if len(uri) != 2 {
					return "", fmt.Errorf("AES-128 key without URI")
				}
				ref, err := url.Parse(uri[1])
				if err != nil {
					return "", fmt.Errorf("invalid HLS key URI")
				}
				keyURL = base.ResolveReference(ref).String()
				if explicit := ivAttribute.FindStringSubmatch(attrs); len(explicit) == 2 {
					iv = strings.ToLower(explicit[1])
				}
			}
			lines[i] = "#EXT-X-KEY:METHOD=NONE"
		case strings.HasPrefix(trimmed, "#"):
		default:
			ref, err := url.Parse(trimmed)
			if err != nil {
				return "", fmt.Errorf("invalid HLS resource URI")
			}
			u := base.ResolveReference(ref)
			if u.Scheme != "http" && u.Scheme != "https" {
				return "", fmt.Errorf("unsupported HLS resource scheme")
			}
			segmentIV := iv
			if keyURL != "" && segmentIV == "" {
				segmentIV = fmt.Sprintf("%032x", sequence)
			}
			local, err := p.register(resource{url: u.String(), layout: base.String(), key: keyURL, iv: segmentIV, only: only,
				discontinuity: discontinuity, programTime: programTime})
			if err != nil {
				return "", err
			}
			lines[i] = local
			sequence++
			if programTime != 0 {
				programTime += duration
			}
		}
	}
	return strings.Join(lines, "\n"), nil
}

// serveLayoutSegment answers a layout resource: the segment, decrypted, in its playlist's layout
// (unchanged when it cannot be rewritten).
func (p *Relay) serveLayoutSegment(ctx context.Context, w http.ResponseWriter, r *http.Request, e entry, body io.Reader) {
	data, err := io.ReadAll(io.LimitReader(body, layoutSegmentLimit+1))
	if err != nil || len(data) > layoutSegmentLimit {
		http.Error(w, "upstream HLS read failed", http.StatusBadGateway)
		return
	}
	if e.key != "" {
		key, err := p.segmentKey(ctx, e.key)
		if err == nil {
			data, err = decryptAES128(data, key, e.iv)
		}
		if err != nil {
			http.Error(w, "HLS segment decryption failed", http.StatusBadGateway)
			return
		}
	}
	w.Header().Set("Content-Type", "video/mp2t")
	w.Header().Set("Accept-Ranges", "none")
	if r.Method == http.MethodHead {
		// Counting a HEAD would skip continuity counters on the GET that follows.
		w.WriteHeader(http.StatusOK)
		return
	}
	layout, anchor := p.layoutFor(e.layout), p.anchorFor(e.resource)
	if normalized, ok := layout.normalize(data, e.only, anchor); ok {
		data = normalized
	} else if e.only == tsAudio {
		layout.anchorPackedAudio(data, anchor)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	w.Write(data)
}

// anchorFor places a segment's discontinuity group on the relay's timeline: its wall-clock start
// in 90 kHz ticks after the first one the relay served (less tsAnchorHeadroom, so a playlist that
// starts a little earlier stays positive). The audio and video playlists of a master share it.
func (p *Relay) anchorFor(r resource) tsAnchor {
	if r.programTime == 0 {
		return tsAnchor{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.epoch == 0 {
		p.epoch = r.programTime
	}
	return tsAnchor{group: r.discontinuity, ticks: (r.programTime-p.epoch)*90 + tsAnchorHeadroom, ok: true}
}

func (p *Relay) layoutFor(playlist string) *tsLayout {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.layouts == nil {
		p.layouts = map[string]*tsLayout{}
	}
	l, ok := p.layouts[playlist]
	if !ok {
		l = newTSLayout()
		p.layouts[playlist] = l
	}
	return l
}

func (p *Relay) segmentKey(ctx context.Context, keyURL string) ([]byte, error) {
	p.mu.Lock()
	key, ok := p.keys[keyURL]
	p.mu.Unlock()
	if ok {
		return key, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, keyURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header = p.headers.Clone()
	resp, err := doWithRetry(ctx, p.client, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("key status %d", resp.StatusCode)
	}
	key, err = io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return nil, err
	}
	if len(key) != 16 {
		return nil, fmt.Errorf("key is %d bytes", len(key))
	}
	p.mu.Lock()
	if p.keys == nil {
		p.keys = map[string][]byte{}
	}
	if len(p.keys) >= 256 {
		clear(p.keys)
	}
	p.keys[keyURL] = key
	p.mu.Unlock()
	return key, nil
}

// decryptAES128 decrypts an HLS AES-128 segment (CBC, PKCS#7 padding) with ivHex (32 hex digits).
func decryptAES128(data, key []byte, ivHex string) ([]byte, error) {
	iv, err := hex.DecodeString(strings.Repeat("0", max(0, 2*aes.BlockSize-len(ivHex))) + ivHex)
	if err != nil || len(iv) != aes.BlockSize {
		return nil, errors.New("invalid IV")
	}
	if len(data) == 0 || len(data)%aes.BlockSize != 0 {
		return nil, errors.New("segment is not whole AES blocks")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(data))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, data)
	pad := int(out[len(out)-1])
	if pad == 0 || pad > aes.BlockSize || pad > len(out) {
		return nil, errors.New("invalid padding")
	}
	return out[:len(out)-pad], nil
}
