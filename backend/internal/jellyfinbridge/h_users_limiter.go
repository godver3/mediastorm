package jellyfinbridge

import (
	"net"
	"sort"
	"time"
)

// evictLocked bounds the map without refusing logins: expired keys go
// first, then the keys with the oldest latest attempt.
func (l *loginLimiter) evictLocked(cutoff time.Time) {
	for key, times := range l.attempts {
		if len(times) == 0 || times[len(times)-1].Before(cutoff) {
			delete(l.attempts, key)
		}
	}
	if len(l.attempts) < loginMaxKeys {
		return
	}
	type entry struct {
		key  string
		last time.Time
	}
	entries := make([]entry, 0, len(l.attempts))
	for key, times := range l.attempts {
		entries = append(entries, entry{key, times[len(times)-1]})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].last.Before(entries[j].last) })
	for _, e := range entries[:len(entries)/2] {
		delete(l.attempts, e.key)
	}
}

// undoLast removes the most recent attempt recorded for key.
func (l *loginLimiter) undoLast(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if times := l.attempts[key]; len(times) > 1 {
		l.attempts[key] = times[:len(times)-1]
	} else {
		delete(l.attempts, key)
	}
}

func (l *loginLimiter) clear(keys ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, key := range keys {
		delete(l.attempts, key)
	}
}

// ipLimitKey groups IPv6 clients by /64 (one subscriber's allocation).
func ipLimitKey(ip string) string {
	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.To4() != nil {
		return ip
	}
	return parsed.Mask(net.CIDRMask(64, 128)).String() + "/64"
}
