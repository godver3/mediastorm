package epg

import (
	"strings"
	"testing"
	"time"

	"novastream/models"
)

func TestChannelsAiringLooksPastNowAndNext(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	prog := func(id, title string, from, to time.Duration) models.EPGProgram {
		return models.EPGProgram{ChannelID: id, Title: title, Start: now.Add(from), Stop: now.Add(to)}
	}
	service := &Service{schedule: &models.EPGSchedule{
		Channels: map[string]models.EPGChannel{"wnbc": {ID: "wnbc", Name: "WNBC"}, "cw": {ID: "cw", Name: "CW"}},
		Programs: map[string][]models.EPGProgram{
			// SNL is the third programme from now: neither current nor next.
			"wnbc": {prog("wnbc", "News", -time.Hour, time.Hour), prog("wnbc", "Dateline", time.Hour, 2*time.Hour), prog("wnbc", "Saturday Night Live", 2*time.Hour, 4*time.Hour)},
			"cw":   {prog("cw", "Saturday Night Live", -time.Hour, time.Hour)},
		},
	}}
	match := func(title string) bool { return strings.Contains(strings.ToLower(title), "saturday night") }

	got := service.ChannelsAiring([]string{"WNBC", "cw", "missing"}, now, now.Add(24*time.Hour), match)
	if _, ok := got["WNBC"]; !ok || len(got) != 2 {
		t.Fatalf("got %v, want WNBC and cw", got)
	}
	if got := service.ChannelsAiring([]string{"WNBC"}, now, now.Add(time.Hour), match); len(got) != 0 {
		t.Fatalf("SNL outside the window should not match, got %v", got)
	}
}
