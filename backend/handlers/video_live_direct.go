package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"novastream/internal/auth"
	"novastream/internal/netproxy"
	"novastream/internal/requestsecurity"

	"github.com/gorilla/mux"
)

const liveDirectTicketTTL = 30 * time.Minute

type liveDirectTarget struct {
	URL            string
	ProxyURL       string
	RequestHeaders map[string]string
	AccountID      string
	Provider       string
	BucketKey      string
	// ShareAlias is the channel as the client asked for it (liveShareAlias).
	ShareAlias  string
	BucketName  string
	MaxStreams  int
	ProfileID   string
	ProfileName string
	// Reservation is the provider slot held for this ticket until the client opens it.
	Reservation string
	ExpiresAt   time.Time
	Active      int
}

func (h *VideoHandler) registerLiveDirectTarget(target liveDirectTarget) string {
	now := time.Now()
	target.ExpiresAt = now.Add(liveDirectTicketTTL)
	target.RequestHeaders = cloneStringMap(target.RequestHeaders)
	ticket := generateSessionID()

	h.liveDirectMu.Lock()
	for id, existing := range h.liveDirectTargets {
		if existing.Active == 0 && now.After(existing.ExpiresAt) {
			delete(h.liveDirectTargets, id)
		}
	}
	h.liveDirectTargets[ticket] = &target
	h.liveDirectMu.Unlock()
	return ticket
}

func cloneStringMap(source map[string]string) map[string]string {
	if len(source) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(source))
	for key, value := range source {
		cloned[key] = value
	}
	return cloned
}

func (h *VideoHandler) acquireLiveDirectTarget(ticket, accountID string) (liveDirectTarget, bool) {
	now := time.Now()
	h.liveDirectMu.Lock()
	defer h.liveDirectMu.Unlock()
	target, ok := h.liveDirectTargets[ticket]
	if !ok || now.After(target.ExpiresAt) || (target.AccountID != "" && target.AccountID != accountID) {
		if ok && target.Active == 0 && now.After(target.ExpiresAt) {
			delete(h.liveDirectTargets, ticket)
		}
		return liveDirectTarget{}, false
	}
	target.Active++
	target.ExpiresAt = now.Add(liveDirectTicketTTL)
	acquired := *target
	// The open stream takes the slot over (see ServeLiveDirect).
	target.Reservation = ""
	return acquired, true
}

func (h *VideoHandler) releaseLiveDirectTarget(ticket string) {
	h.liveDirectMu.Lock()
	defer h.liveDirectMu.Unlock()
	if target, ok := h.liveDirectTargets[ticket]; ok && target.Active > 0 {
		target.Active--
	}
}

// ServeLiveDirect relays the provider's original transport stream without
// transcoding or HLS segmentation. The opaque ticket keeps the upstream URL,
// portal token, MAC address, and provider headers out of the client response.
func (h *VideoHandler) ServeLiveDirect(w http.ResponseWriter, r *http.Request) {
	ticket := strings.TrimSpace(mux.Vars(r)["ticket"])
	if ticket == "" {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodHead {
		if _, ok := h.peekLiveDirectTarget(ticket, auth.GetAccountID(r)); !ok {
			http.NotFound(w, r)
			return
		}
		setLiveDirectResponseHeaders(w.Header(), "video/mp2t")
		w.WriteHeader(http.StatusOK)
		return
	}

	if GetStreamTracker().PlaybackBlocked(r) {
		writeLivePlaybackStopped(w)
		return
	}
	target, ok := h.acquireLiveDirectTarget(ticket, auth.GetAccountID(r))
	if !ok {
		http.NotFound(w, r)
		return
	}
	defer h.releaseLiveDirectTarget(ticket)

	// No overall deadline: the request context ends the stream when the client goes.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// The guide's preview already streams this channel: ride its provider connection.
	shareKey := liveUpstreamShareKey(target.URL, LiveTuningSettings{ProxyURL: target.ProxyURL, RequestHeaders: target.RequestHeaders})
	slot := liveDirectEntry{Provider: target.Provider, BucketKey: target.BucketKey, UpstreamKey: shareKey,
		ProfileID: target.ProfileID, ProfileName: target.ProfileName}
	limitTarget := liveStreamTarget{Provider: target.Provider, BucketKey: target.BucketKey, BucketName: target.BucketName, MaxStreams: target.MaxStreams}
	if sub, joinedKey := sharedLiveUpstreams.JoinChannel(shareKey, target.ShareAlias); sub != nil {
		defer sub.Close()
		slot.UpstreamKey = joinedKey
		slotID, _, _ := admitLiveConnection(h.hlsManager, h.liveRecordingResolver(), limitTarget, slot, target.Reservation, true)
		defer liveDirectStreams.remove(slotID)
		log.Printf("[video] live direct joined shared upstream (%d viewer(s))", sharedLiveUpstreams.Subscribers(joinedKey))
		h.relayLiveDirect(w, r, joinedLiveBody(ctx, sub), "video/mp2t", target, cancel)
		return
	}

	// A reconnect on the same ticket after its slot was released is checked again.
	slotID, usage, admitted := admitLiveConnection(h.hlsManager, h.liveRecordingResolver(), limitTarget, slot, target.Reservation, false)
	if !admitted {
		writeLiveStreamLimitReached(w, limitTarget, usage)
		return
	}
	defer liveDirectStreams.remove(slotID)

	client, err := netproxy.NewHTTPClientWithOptions(netproxy.HTTPClientOptions{
		ResponseHeaderTimeout: defaultStreamOpenTimeout,
	}, target.ProxyURL)
	if err != nil {
		log.Printf("[video] invalid live direct proxy: %v", err)
		http.Error(w, "live stream unavailable", http.StatusBadGateway)
		return
	}
	client = secureLiveRedirects(client, h.configuredExternalHostPolicy())

	upstreamRequest, err := http.NewRequestWithContext(ctx, http.MethodGet, target.URL, nil)
	if err != nil {
		http.Error(w, "live stream unavailable", http.StatusBadGateway)
		return
	}
	applyRequestHeaders(upstreamRequest.Header, target.RequestHeaders)
	if strings.TrimSpace(upstreamRequest.Header.Get("User-Agent")) == "" {
		upstreamRequest.Header.Set("User-Agent", liveStreamUserAgent)
	}

	response, err := client.Do(upstreamRequest)
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			log.Printf("[video] live direct upstream open failed for %s: %v", requestsecurity.URLForLog(target.URL), err)
		}
		http.Error(w, "live stream unavailable", http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	if response.StatusCode >= http.StatusBadRequest {
		log.Printf("[video] live direct upstream returned %d for %s", response.StatusCode, requestsecurity.URLForLog(target.URL))
		http.Error(w, fmt.Sprintf("live stream returned status %d", response.StatusCode), http.StatusBadGateway)
		return
	}

	contentType := strings.TrimSpace(response.Header.Get("Content-Type"))
	if contentType == "" || strings.EqualFold(contentType, "application/octet-stream") {
		contentType = "video/mp2t"
	}
	h.relayLiveDirect(w, r, response.Body, contentType, target, cancel)
}

// relayLiveDirect streams a Stalker channel's body (its own connection, or a joined shared
// upstream) to the client. The status waits for the first body bytes (see liveDirectFirstByteTimeout).
func (h *VideoHandler) relayLiveDirect(w http.ResponseWriter, r *http.Request, body io.ReadCloser, contentType string, target liveDirectTarget, cancel context.CancelFunc) {
	buffer := make([]byte, 256*1024)
	firstN, firstErr := readFirstLiveChunk(body, buffer, liveDirectFirstByteTimeout, func() { _ = body.Close() })
	if firstN == 0 {
		status := http.StatusBadGateway
		if errors.Is(firstErr, errLiveFirstByteTimeout) {
			status = http.StatusGatewayTimeout
		}
		log.Printf("[video] live direct upstream sent no data for %s (status %d): %v", requestsecurity.URLForLog(target.URL), status, firstErr)
		http.Error(w, "live stream sent no data", status)
		return
	}

	setLiveDirectResponseHeaders(w.Header(), contentType)
	w.WriteHeader(http.StatusOK)

	tracker := GetStreamTracker()
	streamID, bytesCounter, activityCounter := tracker.StartStreamWithAccount(r, "stalker-live.ts", 0, 0, 0, target.AccountID)
	tracker.MarkStreamLive(streamID)
	tracker.SetStreamCancel(streamID, cancel)
	defer tracker.EndStream(streamID)

	flusher, _ := w.(http.Flusher)
	var total int64
	for {
		n, readErr := firstN, firstErr
		if firstN > 0 {
			firstN, firstErr = 0, nil
		} else {
			n, readErr = body.Read(buffer)
		}
		if n > 0 {
			if _, writeErr := w.Write(buffer[:n]); writeErr != nil {
				if !errors.Is(writeErr, context.Canceled) && !errors.Is(writeErr, io.EOF) && !isConnectionError(writeErr) {
					log.Printf("[video] live direct client write failed: %v", writeErr)
				}
				return
			}
			total += int64(n)
			atomic.StoreInt64(bytesCounter, total)
			atomic.StoreInt64(activityCounter, time.Now().UnixNano())
			if flusher != nil {
				flusher.Flush()
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) && !errors.Is(readErr, context.Canceled) && !errors.Is(readErr, context.DeadlineExceeded) {
				log.Printf("[video] live direct upstream read failed for %s: %v", requestsecurity.URLForLog(target.URL), readErr)
			}
			return
		}
	}
}

func (h *VideoHandler) peekLiveDirectTarget(ticket, accountID string) (liveDirectTarget, bool) {
	h.liveDirectMu.Lock()
	defer h.liveDirectMu.Unlock()
	target, ok := h.liveDirectTargets[ticket]
	if !ok || time.Now().After(target.ExpiresAt) || (target.AccountID != "" && target.AccountID != accountID) {
		return liveDirectTarget{}, false
	}
	return *target, true
}

func setLiveDirectResponseHeaders(header http.Header, contentType string) {
	header.Set("Content-Type", contentType)
	header.Set("Cache-Control", "no-store, no-cache, must-revalidate, proxy-revalidate")
	header.Set("Pragma", "no-cache")
	header.Set("Expires", "0")
	header.Set("Accept-Ranges", "none")
}
