package database

import ()

// SyncResult represents the result of a sync operation
type SyncResult struct {
	Added   int
	Updated int
	Removed int
}
