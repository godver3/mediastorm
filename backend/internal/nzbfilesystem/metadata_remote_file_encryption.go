package nzbfilesystem

import (
	"context"
	"fmt"
	"io"
	"path/filepath"

	"novastream/internal/database"
	"novastream/internal/encryption"
	metapb "novastream/internal/nzb/metadata/proto"
	"novastream/internal/nzb/utils"
	"novastream/internal/usenet"
)

// wrapWithEncryption wraps a usenet reader with encryption using metadata
func (mvf *MetadataVirtualFile) wrapWithEncryption(start, end int64) (io.ReadCloser, error) {
	if mvf.fileMeta.Encryption == metapb.Encryption_NONE {
		return nil, ErrNoEncryptionParams
	}

	var cipher encryption.Cipher
	switch mvf.fileMeta.Encryption {
	case metapb.Encryption_RCLONE:
		if mvf.rcloneCipher == nil {
			return nil, ErrNoCipherConfig
		}
		cipher = mvf.rcloneCipher
	case metapb.Encryption_HEADERS:
		if mvf.aesCipher == nil {
			return nil, ErrNoCipherConfig
		}
		cipher = mvf.aesCipher
	default:
		return nil, fmt.Errorf("unsupported encryption type: %v", mvf.fileMeta.Encryption)
	}

	// Get password and salt from metadata, with global fallback
	password := mvf.fileMeta.Password
	if password == "" {
		password = mvf.globalPassword
	}

	salt := mvf.fileMeta.Salt
	if salt == "" {
		salt = mvf.globalSalt
	}

	decryptedReader, err := cipher.Open(
		mvf.ctx,
		&utils.RangeHeader{
			Start: start,
			End:   end,
		},
		mvf.fileMeta.FileSize,
		password,
		salt,
		func(ctx context.Context, start, end int64) (io.ReadCloser, error) {
			return mvf.createUsenetReader(ctx, start, end)
		},
	)
	if err != nil {
		return nil, fmt.Errorf(ErrMsgFailedCreateDecryptReader, err)
	}

	return decryptedReader, nil
}

// updateFileHealthOnError updates both metadata and database health status when corruption is detected
func (mvf *MetadataVirtualFile) updateFileHealthOnError(articleErr *usenet.ArticleNotFoundError, hasPartialContent bool) {
	// Determine the appropriate status
	var metadataStatus metapb.FileStatus
	var dbStatus database.HealthStatus

	if hasPartialContent {
		metadataStatus = metapb.FileStatus_FILE_STATUS_PARTIAL
		dbStatus = database.HealthStatusPartial
	} else {
		metadataStatus = metapb.FileStatus_FILE_STATUS_CORRUPTED
		dbStatus = database.HealthStatusCorrupted
	}

	// Update metadata status (non-blocking)
	go func() {
		if err := mvf.metadataService.UpdateFileStatus(mvf.name, metadataStatus); err != nil {
			// Log error but don't fail the read operation
			fmt.Printf("Warning: failed to update metadata status for %s: %v\n", mvf.name, err)
		}
	}()

	// Update database health tracking (non-blocking)
	go func() {
		errorMsg := articleErr.Error()
		sourceNzbPath := &mvf.fileMeta.SourceNzbPath
		if *sourceNzbPath == "" {
			sourceNzbPath = nil
		}

		// Create error details JSON
		errorDetails := fmt.Sprintf(`{"missing_articles": %d, "total_articles": %d, "error_type": "ArticleNotFound"}`,
			1, len(mvf.fileMeta.SegmentData)) // Simplified, could be enhanced

		if err := mvf.healthRepository.UpdateFileHealth(
			mvf.name,
			dbStatus,
			&errorMsg,
			sourceNzbPath,
			&errorDetails,
		); err != nil {
			fmt.Printf("Warning: failed to update file health for %s: %v\n", mvf.name, err)
		}
	}()
}

// isValidEmptyDirectory checks if a path could represent a valid empty directory
// by examining parent directories and path structure
func (mrf *MetadataRemoteFile) isValidEmptyDirectory(normalizedPath string) bool {
	// Root directory is always valid
	if normalizedPath == RootPath {
		return true
	}

	// Get parent directory
	parentDir := filepath.Dir(normalizedPath)
	if parentDir == "." {
		parentDir = RootPath
	}

	// Check if parent directory exists (either physically or as a valid empty directory)
	if mrf.metadataService.DirectoryExists(parentDir) {
		return true
	}

	// Recursively check if parent could be a valid empty directory
	return mrf.isValidEmptyDirectory(parentDir)
}
