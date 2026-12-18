package importer

import (
	"bytes"
	"io"
	"io/fs"

	"github.com/javi11/rarlist"
)

// RAR3/4 use the seven-byte signature; RAR5 has a different version byte.
// Read only the signature; subsequent indexing reuses the filesystem cache.
func isRar3Archive(fsys fs.FS, name string) (bool, error) {
	f, err := fsys.Open(name)
	if err != nil {
		return false, err
	}
	defer f.Close()
	var signature [7]byte
	if _, err := io.ReadFull(f, signature[:]); err != nil {
		return false, err
	}
	return bytes.Equal(signature[:], []byte("Rar!\x1a\x07\x00")), nil
}

// useHeaderPackedSizes makes each file block's per-volume size the RAR5 header's
// data size. rarlist v1.1.5 overwrites VolumeDataSize with the whole volume file
// size (signature, headers and end-of-archive trailer included), so aggregating
// on it overstates the file by every volume's overhead and splices the trailer
// bytes of each volume into the stream: the advertised size runs past the real
// data and players fail reading the end of the file.
func useHeaderPackedSizes(volumes []*rarlist.VolumeIndex) {
	for _, v := range volumes {
		for i := range v.FileBlocks {
			if fb := &v.FileBlocks[i]; fb.PackedSize > 0 && fb.PackedSize < fb.VolumeDataSize {
				fb.VolumeDataSize = fb.PackedSize
			}
		}
	}
}
