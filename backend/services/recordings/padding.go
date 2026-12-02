package recordings

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"novastream/models"
)

var (
	// ErrRecordingFinished: a finished recording's padding cannot change.
	ErrRecordingFinished = errors.New("recording has already finished")
	// ErrRecordingStarted: a started recording's lead-in is already recorded.
	ErrRecordingStarted = errors.New("recording has already started: only the padding after can change")
)

// recordingStop is a running recording's wall-clock stop time, which a padding change moves while
// it records. changed is closed (and replaced) on every move.
type recordingStop struct {
	mu      sync.Mutex
	at      time.Time
	changed chan struct{}
}

func newRecordingStop(at time.Time) *recordingStop {
	return &recordingStop{at: at, changed: make(chan struct{})}
}

func (r *recordingStop) get() (time.Time, <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.at, r.changed
}

func (r *recordingStop) set(at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if at.Equal(r.at) {
		return
	}
	r.at = at
	close(r.changed)
	r.changed = make(chan struct{})
}

func (s *Service) registerStop(id string, at time.Time) *recordingStop {
	stop := newRecordingStop(at)
	s.stops.Store(id, stop)
	return stop
}

func (s *Service) forgetStop(id string) { s.stops.Delete(id) }

// UpdatePadding changes a scheduled or running recording's padding. A pending recording takes
// both; a running one only the padding after (its stop time moves while it records). The
// recording keeps this padding when its rule is expanded or the rule's padding changes.
func (s *Service) UpdatePadding(id string, before, after *int) (models.Recording, error) {
	for _, v := range []*int{before, after} {
		if v != nil && (*v < 0 || *v > maxRecordingPaddingSeconds) {
			return models.Recording{}, ErrPaddingOutOfRange
		}
	}
	unlock := s.lockRecording(id)
	recording, err := s.Get(id)
	if err != nil {
		unlock()
		return models.Recording{}, err
	}
	switch recording.Status {
	case models.RecordingStatusPending:
	case models.RecordingStatusStarting, models.RecordingStatusRunning:
		if before != nil && *before != recording.PaddingBeforeSeconds {
			unlock()
			return models.Recording{}, ErrRecordingStarted
		}
	default:
		unlock()
		return models.Recording{}, ErrRecordingFinished
	}
	if before != nil {
		recording.PaddingBeforeSeconds = *before
	}
	if after != nil {
		recording.PaddingAfterSeconds = *after
	}
	recording.PaddingCustom = true
	recording.UpdatedAt = time.Now().UTC()
	if err := s.repo.Update(context.Background(), recording); err != nil {
		unlock()
		return models.Recording{}, err
	}
	if v, ok := s.stops.Load(id); ok {
		stop := v.(*recordingStop)
		previous, _ := stop.get()
		at := recording.EndAt.Add(time.Duration(recording.PaddingAfterSeconds) * time.Second)
		stop.set(at)
		if !at.Equal(previous) {
			// The running attempt follows the new stop at once; say so now rather than when it ends.
			log.Printf("[recordings] recording id=%s padding changed: stop time moved %s -> %s", id,
				previous.Format(time.RFC3339), at.Format(time.RFC3339))
		}
	}
	unlock()
	if recording.Status == models.RecordingStatusPending {
		// A longer lead-in may put its start in the past: start it now.
		s.maybeStartRecordingImmediately(*recording)
	}
	return *recording, nil
}

// attemptContext ends an attempt at its deadline, with context.DeadlineExceeded as its cause. With
// stop set (a live attempt) the deadline is the stop time, followed as a padding change moves it.
func attemptContext(ctx context.Context, deadline time.Time, stop *recordingStop) (context.Context, context.CancelFunc) {
	if stop == nil {
		return context.WithDeadline(ctx, deadline)
	}
	attemptCtx, cancel := context.WithCancelCause(ctx)
	go func() {
		for {
			at, changed := stop.get()
			timer := time.NewTimer(time.Until(at))
			select {
			case <-timer.C:
				cancel(context.DeadlineExceeded)
				return
			case <-changed:
				timer.Stop()
			case <-attemptCtx.Done():
				timer.Stop()
				return
			}
		}
	}()
	return attemptCtx, func() { cancel(context.Canceled) }
}
