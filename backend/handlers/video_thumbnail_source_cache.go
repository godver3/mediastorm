package handlers

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// pruneSharedSourceCache removes cache files orphaned by older releases or an
// interrupted thumbnail generation. Active generations are kept even when the
// remaining cache temporarily exceeds the configured ceiling.
func (m *ThumbnailManager) pruneSharedSourceCache(now time.Time) {
	if m == nil {
		return
	}
	root := m.sharedSourceCacheRoot()
	entries, err := os.ReadDir(root)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("[thumbnails] unable to inspect transient source cache: %v", err)
		}
		return
	}

	m.mu.Lock()
	active := make(map[string]struct{}, len(m.inFlight))
	for key := range m.inFlight {
		active[key] = struct{}{}
	}
	m.mu.Unlock()

	candidates := make([]thumbnailSourceCacheEntry, 0, len(entries))
	var total int64
	for _, entry := range entries {
		if _, ok := active[entry.Name()]; ok {
			continue
		}
		path := filepath.Join(root, entry.Name())
		info, infoErr := entry.Info()
		if infoErr != nil {
			continue
		}
		// Flat files are leftovers from releases that did not isolate cache data
		// per media key. No running generation can own one after this version starts.
		if !entry.IsDir() || now.Sub(info.ModTime()) > thumbnailSharedSourceCacheMaxAge {
			if removeErr := os.RemoveAll(path); removeErr != nil {
				log.Printf("[thumbnails] unable to prune orphaned source cache %q: %v", entry.Name(), removeErr)
			}
			continue
		}
		size := thumbnailSourceCacheEntrySize(path)
		total += size
		candidates = append(candidates, thumbnailSourceCacheEntry{
			name:    entry.Name(),
			path:    path,
			modTime: info.ModTime(),
			size:    size,
		})
	}

	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].modTime.Before(candidates[j].modTime)
	})
	for _, candidate := range candidates {
		if total <= thumbnailSharedSourceCacheMaxSize {
			break
		}
		if removeErr := os.RemoveAll(candidate.path); removeErr != nil {
			log.Printf("[thumbnails] unable to enforce source cache limit for %q: %v", candidate.name, removeErr)
			continue
		}
		total -= candidate.size
	}
}

func (m *ThumbnailManager) prewarm(cleanPath, sourceURL, authHeader string) {
	// Only remote HTTP sources benefit from a warm connection.
	if m == nil || !isHTTPSourceURL(sourceURL) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), thumbnailSourcePrewarmTimeout)
	defer cancel()
	key := thumbnailKey(cleanPath)
	m.prewarmMu.Lock()
	if last := m.prewarmed[key]; !last.IsZero() && time.Since(last) < thumbnailSourcePrewarmTTL {
		m.prewarmMu.Unlock()
		return
	}
	m.prewarmed[key] = time.Now()
	m.prewarmMu.Unlock()
	if err := m.sourceBridge.prewarm(ctx, key, sourceURL, authHeader); err != nil {
		m.prewarmMu.Lock()
		delete(m.prewarmed, key)
		m.prewarmMu.Unlock()
		log.Printf("[thumbnails] source prewarm failed key=%s path=%q: %v", key, cleanPath, err)
		return
	}
	log.Printf("[thumbnails] source prewarmed key=%s path=%q", key, cleanPath)
}
