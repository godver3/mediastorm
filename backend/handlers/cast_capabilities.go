package handlers

import (
	"novastream/services/castcaps"
)

// CastCapabilitiesHandler exposes what is known about the Cast receivers on the
// LAN. Nothing here ever plays, loads, or launches anything on a receiver:
// every fact is either read passively over HTTP from the device itself, derived
// from a model/firmware prior, or graded from playback the user asked for.
type CastCapabilitiesHandler struct {
	store *castcaps.Store
}

func NewCastCapabilitiesHandler(cacheDir string) *CastCapabilitiesHandler {
	return &CastCapabilitiesHandler{store: castcaps.NewStore(cacheDir)}
}

// Store exposes the cache so session creation can consult it without any I/O.
func (h *CastCapabilitiesHandler) Store() *castcaps.Store {
	if h == nil {
		return nil
	}
	return h.store
}
