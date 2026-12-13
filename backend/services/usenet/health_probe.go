package usenet

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"novastream/config"
	"novastream/internal/usenetpool"
)

// maxPartSize is the largest article body a health check accepts as sane.
const maxPartSize = 32 << 20

// healthVerdict is what probing a sample plan found.
type healthVerdict struct {
	// missing articles no provider has; corrupt articles that are there but
	// do not fit the NZB (wrong part, truncated, ...).
	missing []string
	corrupt []string
	// reasons explain corrupt, warnings flag things that are odd but not a
	// reason to reject (an article without yEnc headers, a bad CRC, a part
	// count that differs from the NZB).
	reasons  []string
	warnings []string
	checked  int
}

func (v healthVerdict) healthy() bool { return len(v.missing) == 0 && len(v.corrupt) == 0 }

// probeSamples fetches the planned articles and judges them. It uses the
// connection pool when the pool serves exactly the providers this check may
// use (it is built from every enabled provider, so a profile limited to some
// of them falls back to direct connections). An error means the check could
// not decide: providers failed or the time ran out before any article was
// found missing or broken.
func (s *Service) probeSamples(ctx context.Context, plan []healthSample, providers []config.UsenetSettings, poolMatchesProviders bool, weight int64) (healthVerdict, error) {
	if prober := s.poolProber(poolMatchesProviders); prober != nil {
		return s.probeWithPool(ctx, prober, plan, weight)
	}
	ids := make([]string, len(plan))
	for i, smp := range plan {
		ids[i] = smp.ID
	}
	// Direct connections count against the same limit as pool probes: they
	// use the same provider accounts.
	n := int64(min(probesPerCheck, len(plan), int(probeSemSize/weight)))
	if err := s.probeSem.Acquire(ctx, weight*n); err != nil {
		return healthVerdict{}, fmt.Errorf("usenet health check undecided: %w", err)
	}
	defer s.probeSem.Release(weight * n)
	ctx, cancel := context.WithTimeout(ctx, healthProbeTimeout)
	defer cancel()
	missing, found, err := s.checkSegmentsWithDialerLimit(ctx, ids, providers, int(n))
	if err != nil {
		return healthVerdict{}, err
	}
	v := healthVerdict{missing: missing, checked: len(plan)}
	if len(missing) > 0 {
		return v, nil
	}
	for _, smp := range plan {
		if p, ok := found[smp.ID]; ok {
			v.judge(smp, p)
		}
	}
	v.crossCheck(plan, found)
	return v, nil
}

func (s *Service) poolProber(poolMatchesProviders bool) usenetpool.Prober {
	if !poolMatchesProviders || s.poolManager == nil || !s.poolManager.HasPool() {
		return nil
	}
	p, err := s.poolManager.GetPool()
	if err != nil {
		return nil
	}
	prober, _ := p.(usenetpool.Prober)
	return prober
}

// probeWithPool fetches the plan through the pool, probesPerCheck at a
// time, and stops at the first article that is missing or broken.
func (s *Service) probeWithPool(ctx context.Context, prober usenetpool.Prober, plan []healthSample, weight int64) (healthVerdict, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		mu       sync.Mutex
		v        healthVerdict
		found    = make(map[string]articleProbe, len(plan))
		firstErr error
		decided  bool
		wg       sync.WaitGroup
		local    = make(chan struct{}, probesPerCheck)
		budgeted bool
	)
	for _, smp := range plan {
		select {
		case local <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		if err := s.probeSem.Acquire(ctx, weight); err != nil {
			<-local
			break
		}
		if !budgeted {
			// The time budget starts with the first probe, not while waiting
			// for other checks to free a slot.
			var stop context.CancelFunc
			ctx, stop = context.WithTimeout(ctx, healthProbeTimeout)
			defer stop()
			budgeted = true
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { s.probeSem.Release(weight); <-local }()
			res, err := prober.Probe(ctx, smp.ID)
			mu.Lock()
			defer mu.Unlock()
			if decided {
				return
			}
			if err == nil || errors.Is(err, usenetpool.ErrArticleNotFoundInProviders) {
				v.checked++
			}
			switch {
			case errors.Is(err, usenetpool.ErrArticleNotFoundInProviders):
				v.missing = append(v.missing, smp.ID)
				decided = true
				cancel()
			case err != nil:
				if firstErr == nil {
					firstErr = err
				}
			default:
				p := fromPoolProbe(res)
				found[smp.ID] = p
				if v.judge(smp, p) {
					decided = true
					cancel()
				}
			}
		}()
	}
	wg.Wait()

	if len(v.missing) > 0 || len(v.corrupt) > 0 {
		return v, nil
	}
	if firstErr == nil && ctx.Err() != nil {
		firstErr = ctx.Err()
	}
	if firstErr != nil {
		return healthVerdict{}, fmt.Errorf("usenet health check undecided: %w", firstErr)
	}
	v.crossCheck(plan, found)
	return v, nil
}

func fromPoolProbe(r usenetpool.ProbeResult) articleProbe {
	p := articleProbe{hasHeaders: r.HasHeaders, decoded: r.Decoded, crcMismatch: r.CRCMismatch}
	if !r.HasHeaders {
		p.decoded = -1
	}
	h := r.Headers
	p.headers = yencPart{name: h.FileName, fileSize: h.FileSize, part: h.PartNumber, total: h.TotalParts, offset: h.Offset, partSize: h.PartSize}
	return p
}

// judge checks one delivered article against its place in the NZB and
// reports whether it is broken.
func (v *healthVerdict) judge(smp healthSample, p articleProbe) bool {
	bad := func(format string, args ...any) bool {
		v.corrupt = append(v.corrupt, smp.ID)
		v.reasons = append(v.reasons, smp.ID+": "+fmt.Sprintf(format, args...))
		return true
	}
	warn := func(format string, args ...any) {
		v.warnings = append(v.warnings, smp.ID+": "+fmt.Sprintf(format, args...))
	}
	if !p.hasHeaders {
		warn("no yEnc headers")
		return false
	}
	h := p.headers
	if h.partSize <= 0 && h.total > 0 && h.part == h.total && h.fileSize > h.offset {
		// v5 leaves the size of a one-byte part (begin == end) at 0; the
		// last part runs to the end of the file.
		h.partSize = h.fileSize - h.offset
	}
	if h.partSize <= 0 {
		warn("no part size")
	}
	switch {
	case h.partSize > maxPartSize:
		return bad("part size %d", h.partSize)
	case h.partSize > 0 && p.decoded >= 0 && p.decoded != h.partSize:
		return bad("body has %d of %d bytes", p.decoded, h.partSize)
	case smp.numberingTrusted && h.part > 0 && h.total > 1 && h.part != int64(smp.number):
		return bad("yEnc part %d where the NZB has segment %d", h.part, smp.number)
	case h.partSize > 0 && h.fileSize > 0 && h.offset+h.partSize > h.fileSize:
		return bad("part ends at %d, past the file size %d", h.offset+h.partSize, h.fileSize)
	}
	if h.total > 0 && smp.fileSegments > 0 && h.total != int64(smp.fileSegments) {
		warn("yEnc says %d parts, the NZB lists %d", h.total, smp.fileSegments)
	}
	if p.crcMismatch {
		warn("CRC mismatch")
	}
	return false
}

// crossCheck compares the articles of each file with each other: they
// must agree on the size of the file they belong to. Names may differ:
// some posters give every article its own obfuscated yEnc name.
func (v *healthVerdict) crossCheck(plan []healthSample, found map[string]articleProbe) {
	type fileInfo struct {
		id   string
		name string
		size int64
	}
	seen := map[int]fileInfo{}
	for _, smp := range plan {
		p, ok := found[smp.ID]
		if !ok || !p.hasHeaders {
			continue
		}
		prev, ok := seen[smp.file]
		if !ok {
			seen[smp.file] = fileInfo{smp.ID, p.headers.name, p.headers.fileSize}
			continue
		}
		switch {
		case prev.size > 0 && p.headers.fileSize > 0 && prev.size != p.headers.fileSize:
			v.corrupt = append(v.corrupt, smp.ID)
			v.reasons = append(v.reasons, fmt.Sprintf("%s: belongs to %q (%d bytes), %s to %q (%d bytes)",
				smp.ID, p.headers.name, p.headers.fileSize, prev.id, prev.name, prev.size))
		case prev.name != "" && p.headers.name != "" && prev.name != p.headers.name:
			v.warnings = append(v.warnings, fmt.Sprintf("%s: yEnc name %q, %s has %q", smp.ID, p.headers.name, prev.id, prev.name))
		}
	}
}
