package importer

import (
	"bytes"
	"fmt"
	"reflect"
)

// get7zFolderOffset calculates the byte offset where a folder's pack data starts.
// This mirrors the streamsInfo.folderOffset() method from the library.
func get7zFolderOffset(siField reflect.Value, folderIndex int) (int64, error) {
	siVal := siField.Elem()

	// Get packInfo.position (starting position of pack data)
	packInfoField := siVal.FieldByName("packInfo")
	if !packInfoField.IsValid() || packInfoField.IsNil() {
		return 0, fmt.Errorf("packInfo is nil")
	}
	packInfoVal := packInfoField.Elem()

	positionField := packInfoVal.FieldByName("position")
	if !positionField.IsValid() {
		return 0, fmt.Errorf("failed to access packInfo.position")
	}
	packPosition := int64(positionField.Uint())

	// Get packInfo.size (slice of pack sizes)
	packSizeField := packInfoVal.FieldByName("size")
	if !packSizeField.IsValid() {
		return 0, fmt.Errorf("failed to access packInfo.size")
	}

	// Get unpackInfo.folder (to calculate packed streams per folder)
	unpackInfoField := siVal.FieldByName("unpackInfo")
	if !unpackInfoField.IsValid() || unpackInfoField.IsNil() {
		return 0, fmt.Errorf("unpackInfo is nil")
	}
	unpackInfoVal := unpackInfoField.Elem()
	foldersField := unpackInfoVal.FieldByName("folder")
	if !foldersField.IsValid() {
		return 0, fmt.Errorf("failed to access folder field")
	}

	// Calculate offset for the target folder
	// This mirrors the logic in streamsInfo.folderOffset()
	offset := uint64(0)
	packIndex := uint64(0)

	for i := 0; i < folderIndex; i++ {
		folderPtr := foldersField.Index(i)
		if folderPtr.IsNil() {
			continue
		}
		folderVal := folderPtr.Elem()

		packedStreamsField := folderVal.FieldByName("packedStreams")
		if !packedStreamsField.IsValid() {
			return 0, fmt.Errorf("failed to access packedStreams field")
		}
		packedStreams := packedStreamsField.Uint()

		// Sum up the sizes of packed streams for this folder
		for j := packIndex; j < packIndex+packedStreams; j++ {
			if int(j) >= packSizeField.Len() {
				break
			}
			offset += packSizeField.Index(int(j)).Uint()
		}
		packIndex += packedStreams
	}

	return packPosition + int64(offset), nil
}

// getCompressionMethodName returns a human-readable name for common 7z compression methods
func getCompressionMethodName(methodID []byte) string {
	switch {
	case bytes.Equal(methodID, []byte{0x00}):
		return "Copy (uncompressed)"
	case bytes.Equal(methodID, []byte{0x03}):
		return "Delta"
	case bytes.Equal(methodID, []byte{0x03, 0x01, 0x01}):
		return "LZMA"
	case bytes.Equal(methodID, []byte{0x21}):
		return "LZMA2"
	case bytes.Equal(methodID, []byte{0x04, 0x01, 0x08}):
		return "Deflate"
	case bytes.Equal(methodID, []byte{0x04, 0x02, 0x02}):
		return "BZip2"
	case bytes.Equal(methodID, []byte{0x04, 0xf7, 0x11, 0x01}):
		return "Zstandard"
	case bytes.Equal(methodID, []byte{0x04, 0xf7, 0x11, 0x02}):
		return "Brotli"
	case bytes.Equal(methodID, []byte{0x04, 0xf7, 0x11, 0x04}):
		return "LZ4"
	case bytes.Equal(methodID, []byte{0x06, 0xf1, 0x07, 0x01}):
		return "AES-256 (encrypted)"
	case bytes.HasPrefix(methodID, []byte{0x03, 0x03}):
		return "BCJ filter"
	default:
		return "unknown"
	}
}
