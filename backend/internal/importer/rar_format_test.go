package importer

import (
	"testing"

	"github.com/javi11/rarlist"
)

// Volume layout of a real RAR5 release (Donkey Kong Country S01E14, iVy): three
// volumes of 102760448, 102760448 and 89325619 bytes whose headers declare 102760156,
// 102760155 and 89325333 bytes of file data (294845644 in all). rarlist reports the
// whole volume sizes instead.
func TestUseHeaderPackedSizesRAR5(t *testing.T) {
	vols := []*rarlist.VolumeIndex{
		{Path: "a.part1.rar", FileBlocks: []rarlist.FileBlock{{Name: "x.mkv", DataPos: 138, PackedSize: 102760156, VolumeDataSize: 102760448, Stored: true}}},
		{Path: "a.part2.rar", FileBlocks: []rarlist.FileBlock{{Name: "x.mkv", DataPos: 139, PackedSize: 102760155, VolumeDataSize: 102760448, Stored: true}}},
		{Path: "a.part3.rar", FileBlocks: []rarlist.FileBlock{{Name: "x.mkv", DataPos: 139, PackedSize: 89325333, VolumeDataSize: 89325619, Stored: true}}},
	}
	useHeaderPackedSizes(vols)
	files := rarlist.AggregateFiles(vols)
	if len(files) != 1 {
		t.Fatalf("files = %d, want 1", len(files))
	}
	if got, want := files[0].TotalPackedSize, int64(294845644); got != want {
		t.Fatalf("TotalPackedSize = %d, want %d", got, want)
	}
	for i, p := range files[0].Parts {
		if p.PackedSize != vols[i].FileBlocks[0].PackedSize {
			t.Errorf("part %d PackedSize = %d, want header %d", i, p.PackedSize, vols[i].FileBlocks[0].PackedSize)
		}
	}
}

// A block whose header size is not smaller than the reported one is left alone.
func TestUseHeaderPackedSizesKeepsSmallerVolumeSize(t *testing.T) {
	vols := []*rarlist.VolumeIndex{{FileBlocks: []rarlist.FileBlock{{Name: "x", PackedSize: 500, VolumeDataSize: 400}, {Name: "y", PackedSize: 0, VolumeDataSize: 300}}}}
	useHeaderPackedSizes(vols)
	if vols[0].FileBlocks[0].VolumeDataSize != 400 || vols[0].FileBlocks[1].VolumeDataSize != 300 {
		t.Fatalf("sizes changed: %+v", vols[0].FileBlocks)
	}
}
