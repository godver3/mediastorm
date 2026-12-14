package metadata

import (
	"fmt"
	"log"
	"os"
	"time"
)

// cleanupLoop periodically cleans up old trailer files
// Stops automatically when no items remain
func (m *TrailerPrequeueManager) cleanupLoop() {
	ticker := time.NewTicker(cleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			hasItems := m.cleanup()
			if !hasItems {
				// No more items - stop the cleanup goroutine
				m.mu.Lock()
				m.cleanupActive = false
				m.mu.Unlock()
				log.Printf("[trailer-prequeue] stopped cleanup goroutine (no items)")
				return
			}
		case <-m.cleanupC:
			m.mu.Lock()
			m.cleanupActive = false
			m.mu.Unlock()
			return
		}
	}
}

// cleanup removes trailer files based on access patterns:
// - Ready trailers not accessed within 1 minute are deleted
// - Accessed trailers are deleted 2 minutes after last access
// - Failed/pending trailers older than maxAge are deleted
// Returns true if there are still items remaining
func (m *TrailerPrequeueManager) cleanup() bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now()
	toDelete := make([]string, 0)

	for id, item := range m.items {
		shouldDelete := false
		reason := ""

		switch item.Status {
		case TrailerStatusReady:
			if item.LastAccessedAt != nil {
				// Was accessed - delete after postAccessTimeout
				if now.Sub(*item.LastAccessedAt) > postAccessTimeout {
					shouldDelete = true
					reason = fmt.Sprintf("accessed %s ago", now.Sub(*item.LastAccessedAt).Round(time.Second))
				}
			} else if item.ReadyAt != nil {
				// Never accessed - delete after unusedTimeout from ready time
				if now.Sub(*item.ReadyAt) > unusedTimeout {
					shouldDelete = true
					reason = fmt.Sprintf("ready but unused for %s", now.Sub(*item.ReadyAt).Round(time.Second))
				}
			}
		case TrailerStatusFailed, TrailerStatusPending, TrailerStatusDownloading:
			// Clean up stale failed/pending items after maxAge
			if now.Sub(item.CreatedAt) > m.maxAge {
				shouldDelete = true
				reason = fmt.Sprintf("stale %s item", item.Status)
			}
		}

		if shouldDelete {
			toDelete = append(toDelete, id)
			log.Printf("[trailer-prequeue] marking for cleanup: %s (%s)", id, reason)
		}
	}

	for _, id := range toDelete {
		item := m.items[id]
		// Delete file if it exists
		if item.FilePath != "" {
			if err := os.Remove(item.FilePath); err != nil && !os.IsNotExist(err) {
				log.Printf("[trailer-prequeue] failed to delete file %s: %v", item.FilePath, err)
			}
		}
		delete(m.items, id)
	}

	if len(toDelete) > 0 {
		log.Printf("[trailer-prequeue] cleanup complete: removed %d trailers", len(toDelete))
	}

	return len(m.items) > 0
}

// Stop stops the cleanup goroutine if running
func (m *TrailerPrequeueManager) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cleanupActive && m.cleanupC != nil {
		close(m.cleanupC)
		m.cleanupActive = false
	}
}
