package integration

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"

	"novastream/internal/usenet"
)

// numberedData is a file in which every eight bytes tell their place.
func numberedData(size int) []byte {
	data := make([]byte, size)
	for i := 0; i+8 <= size; i += 8 {
		binary.BigEndian.PutUint64(data[i:], uint64(i))
	}
	return data
}

// A connection lost while an article is fetched does not cost the player any
// bytes, wherever in the article it happens.
func TestStreamSurvivesADroppedConnection(t *testing.T) {
	data := numberedData(40 * gapArticleSize)
	for _, file := range []string{"movies/a.mkv", "movies/a.mp4"} {
		for _, after := range []int{0, 8, 300_000} {
			t.Run(fmt.Sprintf("%s after %d bytes", file, after), func(t *testing.T) {
				var fetches atomic.Int32
				drops := int32(1)
				if after == 0 {
					drops = 3 // one more than are tried again anyway
				}
				pool := &gapPool{data: data, drop: func(article int) int {
					if article == 20 && fetches.Add(1) <= drops {
						return after
					}
					return -1
				}}
				got, err := readStream(t, gapSystem(t, file, pool), file, "")
				if err != nil || !bytes.Equal(got, data) {
					t.Fatalf("read %d bytes, %v, same as the file up to %d; want all %d", len(got), err, samePrefix(got, data), len(data))
				}
			})
		}
	}
}

// When the connection keeps dropping, the stream breaks off with an error where
// it got to, so that the player asks again from there. The release is not to
// blame: the error must not read as a missing article.
func TestStreamBreaksOffWhenTheConnectionKeepsDropping(t *testing.T) {
	data := numberedData(40 * gapArticleSize)
	for _, after := range []int{0, 300_000} {
		t.Run(fmt.Sprintf("after %d bytes", after), func(t *testing.T) {
			pool := &gapPool{data: data, drop: func(article int) int {
				if article == 20 {
					return after
				}
				return -1
			}}
			got, err := readStream(t, gapSystem(t, "movie.mkv", pool), "movie.mkv", "")
			var missing *usenet.ArticleNotFoundError
			if err == nil || errors.Is(err, io.EOF) || errors.As(err, &missing) {
				t.Errorf("error = %v, want a lost connection", err)
			}
			if want := 20*gapArticleSize + after; len(got) != want || !bytes.Equal(got, data[:want]) {
				t.Errorf("read %d bytes, same as the file up to %d; want %d", len(got), samePrefix(got, data), want)
			}
		})
	}
}

func samePrefix(a, b []byte) int {
	n := min(len(a), len(b))
	for i := range n {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}
