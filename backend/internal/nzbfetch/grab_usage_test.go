package nzbfetch

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"novastream/internal/apiusage"
	"novastream/models"
)

func TestGrabIsRecordedInAPIUsageWithoutCredentials(t *testing.T) {
	f := NewToggled(nil, func() bool { return false })
	client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		return response(200, "<nzb/>"), nil
	})}
	c := models.NZBResult{Title: "Grab.Usage.Release", Indexer: "GrabUsageIndexer"}
	url := "https://grab-usage.example/getnzb/abc123.nzb&i=42&r=SECRETKEY"
	if _, _, err := f.Fetch(context.Background(), client, nil, url, c, ""); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	for _, e := range apiusage.GetTracker().SnapshotOutbound() {
		if e.Provider != "GrabUsageIndexer" {
			continue
		}
		if e.Operation != "NZB grab" || e.Count < 1 || e.SuccessCount < 1 {
			t.Fatalf("unexpected grab entry: %+v", e)
		}
		if strings.Contains(e.LastPath, "SECRETKEY") || strings.Contains(e.Key, "SECRETKEY") {
			t.Fatalf("credentials leaked into usage: %+v", e)
		}
		return
	}
	t.Fatal("grab not recorded in API usage")
}
