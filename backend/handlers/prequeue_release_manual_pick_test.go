package handlers

import (
	"testing"

	"novastream/models"
)

func TestRecordManualReleasePick(t *testing.T) {
	h := &PrequeueHandler{releaseContinuity: newReleaseContinuityMemory()}
	auto := models.NZBResult{Title: "Show.S01E01.1080p.WEB-DL.DDP5.1.H.264-GROUPA"}
	h.releaseContinuity.record("tmdb:tv:1", "p1", "series", &auto)

	pick := models.NZBResult{Title: "Show.S01E02.2160p.WEB-DL.DDP5.1.H.265-GROUPB"}
	h.RecordManualReleasePick(" tmdb:tv:1 ", "p1", pick)
	fp, ok := h.releaseContinuity.lookup("tmdb:tv:1", "p1", nil)
	if !ok || fp != fingerprintRelease(pick.Title) {
		t.Fatalf("hand pick not remembered: %+v %v", fp, ok)
	}

	h.RecordManualReleasePick("tmdb:movie:2", "p1", pick)
	if _, ok := h.releaseContinuity.lookup("tmdb:movie:2", "p1", nil); ok {
		t.Fatal("movie pick recorded")
	}

	var nilHandler *PrequeueHandler
	nilHandler.RecordManualReleasePick("tmdb:tv:1", "p1", pick)
}
