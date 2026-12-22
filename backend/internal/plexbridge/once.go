package plexbridge

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"sync"

	"novastream/internal/jellyfinbridge/dto"
)

// A page of rows asks for the same few lists again and again: every row of a
// library filters its titles, every show on "On Deck" its episodes. Within one
// request each is fetched once.

type listsKey struct{}

type requestLists struct {
	mu  sync.Mutex
	all map[string]*requestList
}

type requestList struct {
	once  sync.Once
	items []dto.BaseItemDto
	err   error
}

// remembering prepares a request for listOnce.
func remembering(ctx context.Context) context.Context {
	return context.WithValue(ctx, listsKey{}, &requestLists{all: map[string]*requestList{}})
}

// listOnce is list for what does not change while a request is answered. The
// slice belongs to the caller.
func (s *Server) listOnce(r *http.Request, path string, q url.Values) ([]dto.BaseItemDto, error) {
	lists, ok := r.Context().Value(listsKey{}).(*requestLists)
	if !ok {
		return s.list(r, path, q)
	}
	key := who(r).Profile.ID + " " + path + "?" + q.Encode()
	lists.mu.Lock()
	l := lists.all[key]
	if l == nil {
		l = &requestList{}
		lists.all[key] = l
	}
	lists.mu.Unlock()
	l.once.Do(func() { l.items, l.err = s.list(r, path, q) })
	return slices.Clone(l.items), l.err
}
