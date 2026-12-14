package recordings

import (
	"fmt"
	"net/url"
)

// variantStreams records a variant from its own playlists: FFmpeg reads the variant's media
// playlist and its audio renditions as inputs rather than the master, which it would fetch again
// itself (a master that changed in between could put another variant at the chosen position).
//
// A rendition read on its own carries no language (FFmpeg takes it from the master's
// EXT-X-MEDIA), so the recording sets it by output position. The sound comes in the order the
// master declares it: first what is muxed into the variant (an EXT-X-MEDIA without URI, labelled
// likewise), then the renditions. Sound muxed into the variant that the master does not declare
// follows them and keeps its own language. Each rendition contributes at most its first audio
// stream, so a rendition playlist carrying several cannot move the labels after it; the positions
// still assume one track per declaration, as HLS has it.
func variantStreams(masterBody string, master *url.URL, variant hlsVariant) recordingStreamChoice {
	group := variant.audioGroup
	if group == "" {
		group = hlsAudioGroup(masterBody, master, variant.uri)
	}
	var muxed, separate []hlsRendition
	for _, rendition := range hlsAudioRenditionList(masterBody, master, group) {
		if rendition.uri == "" {
			muxed = append(muxed, rendition)
		} else {
			separate = append(separate, rendition)
		}
	}
	inputs := []string{variant.uri}
	maps := []string{"-map", "0:v"}
	var languages []string
	track := 0
	label := func(language string) {
		if language != "" {
			languages = append(languages, fmt.Sprintf("-metadata:s:a:%d", track), "language="+language)
		}
		track++
	}
	for i, rendition := range muxed {
		maps = append(maps, "-map", fmt.Sprintf("0:a:%d?", i))
		label(rendition.language)
	}
	for i, rendition := range separate {
		inputs = append(inputs, rendition.uri)
		maps = append(maps, "-map", fmt.Sprintf("%d:a:0?", i+1))
		label(rendition.language)
	}
	if len(muxed) == 0 {
		maps = append(maps, "-map", "0:a?") // sound muxed into the variant without a declaration
	}
	maps = append(maps, languages...)
	return recordingStreamChoice{
		maps:      maps,
		variant:   variant.uri,
		inputs:    inputs,
		signature: variant.signature,
		playlist:  master.String(),
	}
}
