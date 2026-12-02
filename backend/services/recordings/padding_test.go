package recordings

import (
	"context"
	"errors"
	"testing"
	"time"

	"novastream/models"
)

func intp(v int) *int { return &v }

func TestUpdatePaddingPending(t *testing.T) {
	start := time.Now().Add(2 * time.Hour).UTC()
	repo := newFakeRecordingRepo(models.Recording{ID: "r1", Status: models.RecordingStatusPending,
		StartAt: start, EndAt: start.Add(time.Hour), PaddingBeforeSeconds: 300, PaddingAfterSeconds: 300})
	svc := NewService(repo, "", t.TempDir())
	got, err := svc.UpdatePadding("r1", intp(600), intp(1200))
	if err != nil {
		t.Fatal(err)
	}
	if got.PaddingBeforeSeconds != 600 || got.PaddingAfterSeconds != 1200 || !got.PaddingCustom {
		t.Fatalf("got %+v", got)
	}
	stored, _ := svc.Get("r1")
	if stored.PaddingAfterSeconds != 1200 || !stored.PaddingCustom {
		t.Fatalf("stored %+v", stored)
	}
}

func TestUpdatePaddingRunningMovesStop(t *testing.T) {
	end := time.Now().Add(time.Hour).UTC()
	repo := newFakeRecordingRepo(models.Recording{ID: "r1", Status: models.RecordingStatusRunning,
		StartAt: end.Add(-time.Hour), EndAt: end, PaddingBeforeSeconds: 300, PaddingAfterSeconds: 300})
	svc := NewService(repo, "", t.TempDir())
	stop := svc.registerStop("r1", end.Add(5*time.Minute))
	if _, err := svc.UpdatePadding("r1", intp(60), nil); !errors.Is(err, ErrRecordingStarted) {
		t.Fatalf("before change on running recording: err = %v", err)
	}
	if _, err := svc.UpdatePadding("r1", intp(300), intp(1800)); err != nil {
		t.Fatal(err)
	}
	if at, _ := stop.get(); !at.Equal(end.Add(30 * time.Minute)) {
		t.Fatalf("stop = %s, want %s", at, end.Add(30*time.Minute))
	}
}

func TestUpdatePaddingFinishedAndRange(t *testing.T) {
	repo := newFakeRecordingRepo(models.Recording{ID: "r1", Status: models.RecordingStatusCompleted})
	svc := NewService(repo, "", t.TempDir())
	if _, err := svc.UpdatePadding("r1", nil, intp(60)); !errors.Is(err, ErrRecordingFinished) {
		t.Fatalf("err = %v", err)
	}
	if _, err := svc.UpdatePadding("r1", nil, intp(3601)); !errors.Is(err, ErrPaddingOutOfRange) {
		t.Fatalf("err = %v", err)
	}
}

func TestAttemptContextFollowsMovedStop(t *testing.T) {
	stop := newRecordingStop(time.Now().Add(50 * time.Millisecond))
	ctx, cancel := attemptContext(context.Background(), time.Time{}, stop)
	defer cancel()
	stop.set(time.Now().Add(300 * time.Millisecond))
	select {
	case <-ctx.Done():
		t.Fatal("attempt ended at the old stop time")
	case <-time.After(150 * time.Millisecond):
	}
	select {
	case <-ctx.Done():
		if !errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
			t.Fatalf("cause = %v", context.Cause(ctx))
		}
	case <-time.After(time.Second):
		t.Fatal("attempt did not end at the moved stop time")
	}
}
