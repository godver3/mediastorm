package scheduler

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"novastream/config"
	"novastream/models"
)

type fakeRemoteMediaSyncer struct {
	fail   string
	synced []string
}

func (f *fakeRemoteMediaSyncer) ListLibraries(context.Context) ([]models.RemoteMediaLibrary, error) {
	return []models.RemoteMediaLibrary{
		{ID: "jf", Name: "TV", Provider: models.MediaSourceJellyfin},
		{ID: "px", Name: "Movies", Provider: models.MediaSourcePlex},
	}, nil
}

func (f *fakeRemoteMediaSyncer) Sync(_ context.Context, id string) (int, error) {
	f.synced = append(f.synced, id)
	if id == f.fail {
		return 0, errors.New("server offline")
	}
	return 10, nil
}

func TestExecuteLibraryScanRemote(t *testing.T) {
	tests := []struct {
		name, library, fail, wantErr string
		want                         []string
		count                        int
	}{
		{name: "all without local libraries", library: config.ScheduledTaskLocalMediaAllLibraries, want: []string{"jf", "px"}, count: 20},
		{name: "single plex library", library: "px", want: []string{"px"}, count: 10},
		{name: "failure does not stop others", library: config.ScheduledTaskLocalMediaAllLibraries, fail: "jf", wantErr: "server offline", want: []string{"jf", "px"}, count: 10},
		{name: "deleted library", library: "gone", wantErr: "no longer exists"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			remote := &fakeRemoteMediaSyncer{fail: tt.fail}
			svc := &Service{localMediaService: &fakeLocalMediaScanner{}, remoteMediaService: remote}
			result, err := svc.executeLocalMediaScan(config.ScheduledTask{Config: map[string]string{"libraryId": tt.library}})
			if tt.wantErr == "" && err != nil {
				t.Fatal(err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			if !reflect.DeepEqual(remote.synced, tt.want) || result.Count != tt.count {
				t.Fatalf("synced = %v, count = %d", remote.synced, result.Count)
			}
		})
	}
}

// TestScheduledLibrariesAreWatched: local libraries with an enabled recurring
// scan are watched, alone or through the task for all of them.
func TestScheduledLibrariesAreWatched(t *testing.T) {
	task := func(library string, enabled bool, frequency config.ScheduledTaskFrequency) config.ScheduledTask {
		return config.ScheduledTask{Type: config.ScheduledTaskTypeLocalMediaScan, Enabled: enabled, Frequency: frequency,
			Config: map[string]string{"libraryId": library}}
	}
	hourly := config.ScheduledTaskFrequencyHourly
	for name, tc := range map[string]struct {
		tasks []config.ScheduledTask
		want  string
	}{
		"none":     {nil, ""},
		"one":      {[]config.ScheduledTask{task("a", true, hourly), task("remote", true, hourly)}, "a"},
		"disabled": {[]config.ScheduledTask{task("a", false, hourly), task("b", true, hourly)}, "b"},
		"once":     {[]config.ScheduledTask{task("a", true, config.ScheduledTaskFrequencyOnce)}, ""},
		"all":      {[]config.ScheduledTask{task(config.ScheduledTaskLocalMediaAllLibraries, true, hourly)}, "a b"},
		"other":    {[]config.ScheduledTask{{Type: config.ScheduledTaskTypeBackup, Enabled: true, Frequency: hourly, Config: map[string]string{"libraryId": "a"}}}, ""},
	} {
		scanner := &fakeLocalMediaScanner{libraries: []models.LocalMediaLibrary{{ID: "a"}, {ID: "b"}}, watched: []string{"before"}}
		(&Service{localMediaService: scanner}).watchScannedLibraries(tc.tasks)
		if got := strings.Join(scanner.watched, " "); got != tc.want {
			t.Errorf("%s: watched %q, want %q", name, got, tc.want)
		}
	}
}

// TestLibraryScanLeavesBusyLibrary: that a library is being scanned already
// does not fail the task.
func TestLibraryScanLeavesBusyLibrary(t *testing.T) {
	scanner := &fakeLocalMediaScanner{libraries: []models.LocalMediaLibrary{{ID: "a"}, {ID: "b"}}, busy: "a"}
	result, err := (&Service{localMediaService: scanner}).executeLocalMediaScan(config.ScheduledTask{
		Config: map[string]string{"libraryId": config.ScheduledTaskLocalMediaAllLibraries}})
	if err != nil || strings.Join(scanner.scanned, " ") != "b" || !strings.Contains(result.Message, "1 of 2 libraries") {
		t.Fatalf("scanned %q, %+v, %v", scanner.scanned, result, err)
	}
}
