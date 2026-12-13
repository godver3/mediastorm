package usenet

import (
	"crypto/sha256"
	"encoding/binary"
	"regexp"
	"strings"
)

// healthSampleVersion changes whenever the sampling plan or the verdict
// rules change, so cached verdicts from an older plan are not reused.
const healthSampleVersion = "3"

const (
	minMidFileProbes = 3
	maxMidFileProbes = 8
	// One more mid-file probe per this many payload articles.
	articlesPerExtraProbe = 2000
)

// healthSample is one article picked for a health check.
type healthSample struct {
	ID string
	// file indexes nzbMetadata.Files; seg is the article's position in that
	// file (after sorting by segment number).
	file int
	seg  int
	// number is the NZB segment number (1-based), 0 when unknown.
	number int
	// fileSegments is the number of articles of the file in the NZB.
	fileSegments int
	// numberingTrusted is true when the file's segment numbers are exactly
	// 1..fileSegments, so number must equal the yEnc part number.
	numberingTrusted bool
}

// planHealthSamples picks the articles a health check probes: the first
// and last article of the payload and a handful spread over the middle,
// where takedowns tend to hide while the ends stay. The import that runs
// next to the check reads the first and last article of every volume
// anyway, so mid-file picks avoid volume edges. The plan only depends on
// the NZB, so a cached verdict always belongs to the same articles.
func planHealthSamples(meta nzbMetadata, nzb []byte) []healthSample {
	files := payloadFileIndexes(meta)
	type ref struct{ file, seg int }
	var refs []ref
	for _, fi := range files {
		for si := range meta.Files[fi].Segments {
			refs = append(refs, ref{fi, si})
		}
	}
	total := len(refs)
	if total == 0 {
		return nil
	}

	mid := minMidFileProbes + total/articlesPerExtraProbe
	if mid > maxMidFileProbes {
		mid = maxMidFileProbes
	}

	var picks []int
	if total <= mid+2 {
		for i := range refs {
			picks = append(picks, i)
		}
	} else {
		seed := planSeed(meta)
		picks = append(picks, 0)
		interior := total - 2 // positions 1 .. total-2
		isEdge := func(i int) bool {
			f := meta.Files[refs[i].file]
			return len(f.Segments) > 2 && (refs[i].seg == 0 || refs[i].seg == len(f.Segments)-1)
		}
		for k := 0; k < mid; k++ {
			lo := 1 + k*interior/mid
			hi := 1 + (k+1)*interior/mid // exclusive
			if hi <= lo {
				continue
			}
			i := lo + int(splitmix(seed+uint64(k))%uint64(hi-lo))
			if isEdge(i) {
				switch {
				case i+1 < hi && !isEdge(i+1):
					i++
				case i-1 >= lo && !isEdge(i-1):
					i--
				}
			}
			picks = append(picks, i)
		}
		picks = append(picks, total-1)
	}

	seen := make(map[string]struct{}, len(picks))
	samples := make([]healthSample, 0, len(picks))
	for _, i := range picks {
		r := refs[i]
		f := meta.Files[r.file]
		id := f.Segments[r.seg]
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		s := healthSample{ID: id, file: r.file, seg: r.seg, fileSegments: len(f.Segments), numberingTrusted: f.NumberedFromOne}
		if r.seg < len(f.Numbers) {
			s.number = f.Numbers[r.seg]
		}
		samples = append(samples, s)
	}
	return samples
}

// payloadFileIndexes returns the files that carry the release: video files
// and archive volumes, not PAR2, NFO, SFV or pictures. Sample clips only
// count when nothing else does.
func payloadFileIndexes(meta nzbMetadata) []int {
	var payload, samples, other []int
	for i, f := range meta.Files {
		switch {
		case isLikelyPayloadSubject(f.Subject) && isSampleSubject(f.Subject):
			samples = append(samples, i)
		case isLikelyPayloadSubject(f.Subject):
			payload = append(payload, i)
		case !isIgnoredSubject(f.Subject):
			other = append(other, i)
		}
	}
	switch {
	case len(payload) > 0:
		return payload
	case len(samples) > 0:
		return samples
	case len(other) > 0:
		return other
	}
	all := make([]int, len(meta.Files))
	for i := range all {
		all[i] = i
	}
	return all
}

var sampleNameRE = regexp.MustCompile(`(^|[^a-z0-9])sample([^a-z0-9]|$)`)

func isSampleSubject(subject string) bool {
	name := strings.ToLower(extractSubjectFileName(subject))
	if name == "" {
		name = strings.ToLower(subject)
	}
	return sampleNameRE.MatchString(name)
}

func planSeed(meta nzbMetadata) uint64 {
	sum := nzbContentHash(meta)
	return binary.LittleEndian.Uint64(sum[:8])
}

// nzbContentHash identifies an NZB by its articles: the message IDs of each
// file, in order. Indexers such as NZBGeek rewrite the <head> metadata (title,
// name) with random values on every download, so hashing the raw bytes would
// give the same release a new cache key and a new sampling plan each time.
func nzbContentHash(meta nzbMetadata) [sha256.Size]byte {
	h := sha256.New()
	for _, f := range meta.Files {
		for _, id := range f.Segments {
			h.Write([]byte(id))
			h.Write([]byte{0})
		}
		h.Write([]byte{1})
	}
	var sum [sha256.Size]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

// splitmix is a small, well-mixing hash for spreading picks within a band.
func splitmix(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}
