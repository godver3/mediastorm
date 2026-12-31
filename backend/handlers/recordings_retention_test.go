package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/mux"

	"novastream/config"
	"novastream/internal/auth"
	"novastream/models"
	"novastream/services/recordings"
)

type fakeRetentionService struct {
	recordings *fakeRecordingService
	usageFor   []string
	streamed   []string
	// defaultKeep is the server's default keep (keep all when unset).
	defaultKeep models.RecordingKeep
}

func (f *fakeRetentionService) SetProtected(id string, protected bool) error {
	f.recordings.recording.Protected = protected
	return nil
}

func (f *fakeRetentionService) SetWatched(userID, id string, watched bool) error {
	if userID != f.recordings.recording.UserID {
		return recordings.ErrRecordingNotFound
	}
	if watched {
		at := f.recordings.recording.CreatedAt
		f.recordings.recording.WatchedAt = &at
	} else {
		f.recordings.recording.WatchedAt = nil
	}
	return nil
}

func (f *fakeRetentionService) DefaultKeep() models.RecordingKeep {
	return f.defaultKeep.Effective()
}

// PreviewDefaultKeep: a stricter keep than all deletes two recordings.
func (f *fakeRetentionService) PreviewDefaultKeep(_ context.Context, keep models.RecordingKeep) (models.RecordingKeepPreview, error) {
	keep, err := recordings.NormalizeDefaultKeep(keep)
	if err != nil {
		return models.RecordingKeepPreview{}, err
	}
	preview := models.RecordingKeepPreview{Keep: keep}
	if keep.Mode != models.RecordingKeepAll {
		preview.Recordings, preview.Bytes = 2, 20
	}
	return preview, nil
}

func (f *fakeRetentionService) NoteStreamAccess(recordingID string) {
	f.streamed = append(f.streamed, recordingID)
}

func (f *fakeRetentionService) StorageUsage(profileID string) (models.RecordingStorage, error) {
	f.usageFor = append(f.usageFor, profileID)
	usage := models.RecordingStorage{UsedBytes: 300, MaxBytes: 1000, DefaultKeep: f.DefaultKeep()}
	if profileID != "" {
		usage.ProfileUsedBytes = 100
	}
	return usage, nil
}

type fakeRuleService struct {
	created []models.RecordingRule
	updates []models.UpdateRecordingRuleRequest
	rule    models.RecordingRule
}

func (f *fakeRuleService) GetRule(id string) (*models.RecordingRule, error) {
	if id != f.rule.ID {
		return nil, nil
	}
	rule := f.rule
	return &rule, nil
}

func (f *fakeRuleService) ListRules(string, bool) ([]models.RecordingRule, error) {
	return []models.RecordingRule{f.rule}, nil
}

func (f *fakeRuleService) CreateRule(rule models.RecordingRule) (models.RecordingRule, error) {
	if rule.Pattern == "Twice" {
		return models.RecordingRule{}, recordings.ErrRuleExists
	}
	f.created = append(f.created, rule)
	return rule, nil
}

func (f *fakeRuleService) UpdateRule(id string, update models.UpdateRecordingRuleRequest) (models.RecordingRule, error) {
	f.updates = append(f.updates, update)
	return f.rule, nil
}

func (f *fakeRuleService) DeleteRule(string) error { return nil }

// retentionHandler has profile-1 of acct-1 with recording rec-1, and
// profile-2 of acct-2.
func retentionHandler() (*RecordingsHandler, *fakeRecordingService, *fakeRetentionService, *fakeRuleService) {
	service := &fakeRecordingService{recording: models.Recording{ID: "rec-1", UserID: "profile-1", Status: models.RecordingStatusCompleted}}
	users := &fakeRecordingUsersProvider{users: []models.User{
		{ID: "profile-1", AccountID: "acct-1"}, {ID: "profile-2", AccountID: "acct-2"},
	}}
	retention := &fakeRetentionService{recordings: service}
	rules := &fakeRuleService{rule: models.RecordingRule{ID: "rule-1", UserID: "profile-1"}}
	h := NewRecordingsHandler(service, users)
	h.SetRetentionService(retention)
	h.SetRuleService(rules)
	return h, service, retention, rules
}

func asAccount(r *http.Request, accountID string) *http.Request {
	ctx := context.WithValue(r.Context(), auth.ContextKeyAccountID, accountID)
	return r.WithContext(context.WithValue(ctx, auth.ContextKeyIsMaster, false))
}

func asMaster(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), auth.ContextKeyIsMaster, true))
}

func patchRecording(h *RecordingsHandler, req *http.Request) *httptest.ResponseRecorder {
	req = mux.SetURLVars(req, map[string]string{"recordingID": "rec-1"})
	rec := httptest.NewRecorder()
	h.UpdateRecording(rec, req)
	return rec
}

func TestRecordingPatchProtectAndWatched(t *testing.T) {
	h, service, _, _ := retentionHandler()
	req := asAccount(httptest.NewRequest(http.MethodPatch, "/api/live/recordings/rec-1",
		strings.NewReader(`{"profileId":"profile-1","protected":true,"watched":true}`)), "acct-1")
	rec := patchRecording(h, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	var got models.Recording
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if !got.Protected || got.WatchedAt == nil || !service.recording.Protected {
		t.Fatalf("recording = %+v", got)
	}
	rec = patchRecording(h, asMaster(httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(`{"protected":false,"watched":false}`))))
	if rec.Code != http.StatusOK || service.recording.Protected || service.recording.WatchedAt != nil {
		t.Fatalf("unprotect: %d %+v", rec.Code, service.recording)
	}
}

func TestRecordingPatchOwnership(t *testing.T) {
	h, service, _, _ := retentionHandler()
	// Another account's recording does not exist for it.
	rec := patchRecording(h, asAccount(httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(`{"protected":true}`)), "acct-2"))
	if rec.Code != http.StatusNotFound || service.recording.Protected {
		t.Fatalf("other account: %d, protected=%v", rec.Code, service.recording.Protected)
	}
	// Naming another profile is refused.
	rec = patchRecording(h, asAccount(httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(`{"profileId":"profile-2","protected":true}`)), "acct-1"))
	if rec.Code != http.StatusBadRequest || service.recording.Protected {
		t.Fatalf("profile mismatch: %d, protected=%v", rec.Code, service.recording.Protected)
	}
	// Nothing to change.
	if rec := patchRecording(h, asMaster(httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(`{"profileId":"profile-1"}`)))); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty patch: %d", rec.Code)
	}
	// Without retention: unavailable, not silently ignored.
	plain := NewRecordingsHandler(service, nil)
	if rec := patchRecording(plain, asMaster(httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(`{"protected":true}`)))); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("without retention: %d", rec.Code)
	}
}

func TestRecordingRuleKeep(t *testing.T) {
	h, _, _, rules := retentionHandler()
	create := func(body string) int {
		req := asAccount(httptest.NewRequest(http.MethodPost, "/api/live/recording-rules", strings.NewReader(body)), "acct-1")
		rec := httptest.NewRecorder()
		h.CreateRule(rec, req)
		return rec.Code
	}
	if code := create(`{"profileId":"profile-1","matchType":"title","pattern":"News","keep":{"mode":"latest","n":5}}`); code != http.StatusCreated {
		t.Fatalf("create with keep: %d", code)
	}
	if code := create(`{"profileId":"profile-1","matchType":"title","pattern":"Other"}`); code != http.StatusCreated {
		t.Fatalf("create without keep: %d", code)
	}
	if len(rules.created) != 2 || rules.created[0].Keep != (models.RecordingKeep{Mode: models.RecordingKeepLatest, N: 5}) ||
		rules.created[1].Keep != (models.RecordingKeep{Mode: models.RecordingKeepDefault}) {
		t.Fatalf("created = %+v", rules.created)
	}
	for _, body := range []string{
		`{"profileId":"profile-1","matchType":"title","pattern":"x","keep":{"mode":"latest"}}`,
		`{"profileId":"profile-1","matchType":"title","pattern":"x","keep":{"mode":"days","n":1001}}`,
		`{"profileId":"profile-1","matchType":"title","pattern":"x","keep":{"mode":"forever"}}`,
	} {
		if code := create(body); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", body, code)
		}
	}
	if len(rules.created) != 2 {
		t.Fatal("an invalid keep reached the service")
	}
	if code := create(`{"profileId":"profile-1","matchType":"title","pattern":"Twice"}`); code != http.StatusConflict {
		t.Errorf("a rule there is already: %d, want 409", code)
	}

	update := func(body string) int {
		req := asAccount(httptest.NewRequest(http.MethodPut, "/api/live/recording-rules/rule-1", strings.NewReader(body)), "acct-1")
		req = mux.SetURLVars(req, map[string]string{"ruleID": "rule-1"})
		rec := httptest.NewRecorder()
		h.UpdateRule(rec, req)
		return rec.Code
	}
	if code := update(`{"keep":{"mode":"days","n":0}}`); code != http.StatusBadRequest {
		t.Fatalf("invalid keep update: %d", code)
	}
	if code := update(`{"keep":{"mode":"watched","n":3}}`); code != http.StatusOK {
		t.Fatalf("keep update: %d", code)
	}
	if len(rules.updates) != 1 || *rules.updates[0].Keep != (models.RecordingKeep{Mode: models.RecordingKeepWatched}) {
		t.Fatalf("updates = %+v", rules.updates)
	}
}

func TestRecordingStorageScopes(t *testing.T) {
	h, _, retention, _ := retentionHandler()
	get := func(req *http.Request) (int, models.RecordingStorage) {
		rec := httptest.NewRecorder()
		h.Storage(rec, req)
		var usage models.RecordingStorage
		_ = json.NewDecoder(rec.Body).Decode(&usage)
		return rec.Code, usage
	}
	// The administrator: everything, or a profile.
	if code, usage := get(asMaster(httptest.NewRequest(http.MethodGet, "/api/live/recording-storage", nil))); code != http.StatusOK || usage.UsedBytes != 300 || usage.ProfileUsedBytes != 0 {
		t.Fatalf("master: %d %+v", code, usage)
	}
	if code, usage := get(asMaster(httptest.NewRequest(http.MethodGet, "/api/live/recording-storage?profileId=profile-2", nil))); code != http.StatusOK || usage.ProfileUsedBytes != 100 {
		t.Fatalf("master for a profile: %d %+v", code, usage)
	}
	// An account: only its own profiles, and one is required.
	if code, _ := get(asAccount(httptest.NewRequest(http.MethodGet, "/api/live/recording-storage", nil), "acct-1")); code != http.StatusBadRequest {
		t.Fatalf("account without profile: %d", code)
	}
	if code, _ := get(asAccount(httptest.NewRequest(http.MethodGet, "/api/live/recording-storage?profileId=profile-2", nil), "acct-1")); code != http.StatusNotFound {
		t.Fatalf("another account's profile: %d", code)
	}
	// It sees its profile's use only, not the server's totals, free space or limits.
	if code, usage := get(asAccount(httptest.NewRequest(http.MethodGet, "/api/live/recording-storage?profileId=profile-1", nil), "acct-1")); code != http.StatusOK ||
		usage != (models.RecordingStorage{UsedBytes: 100, ProfileUsedBytes: 100, ProfileOnly: true, DefaultKeep: models.RecordingKeep{Mode: models.RecordingKeepAll}}) {
		t.Fatalf("own profile: %d %+v", code, usage)
	}
	if code, usage := get(asMaster(httptest.NewRequest(http.MethodGet, "/api/live/recording-storage?profileId=profile-2", nil))); code != http.StatusOK || usage.ProfileOnly || usage.MaxBytes != 1000 {
		t.Fatalf("master keeps the server's view: %d %+v", code, usage)
	}
	if strings.Join(retention.usageFor, ",") != ",profile-2,profile-1,profile-2" {
		t.Fatalf("usage asked for %q", retention.usageFor)
	}
}

// Reading a recording's file counts as playing it (retention keeps it a
// while), also without progress reports.
func TestRecordingStreamNotesAccess(t *testing.T) {
	h, service, retention, _ := retentionHandler()
	path := t.TempDir() + "/rec-1.ts"
	if err := os.WriteFile(path, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	service.recording.OutputPath = path
	req := mux.SetURLVars(asMaster(httptest.NewRequest(http.MethodGet, "/api/live/recordings/rec-1/stream", nil)), map[string]string{"recordingID": "rec-1"})
	rec := httptest.NewRecorder()
	h.Stream(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "0123456789" {
		t.Fatalf("stream: %d %q", rec.Code, rec.Body.String())
	}
	if strings.Join(retention.streamed, ",") != "rec-1" {
		t.Fatalf("stream access noted for %q", retention.streamed)
	}
}

// Rules and recordings report their keep as stored ("default" stays
// "default") and the keep that applies as effectiveKeep.
func TestRecordingResponsesResolveDefaultKeep(t *testing.T) {
	h, service, retention, rules := retentionHandler()
	keepDefault := models.RecordingKeep{Mode: models.RecordingKeepDefault}
	latest3 := models.RecordingKeep{Mode: models.RecordingKeepLatest, N: 3}
	retention.defaultKeep = latest3
	service.recording.Keep = keepDefault
	rules.rule.Keep = keepDefault

	serve := func(handler http.HandlerFunc, req *http.Request) []byte {
		t.Helper()
		rec := httptest.NewRecorder()
		handler(rec, req)
		if rec.Code/100 != 2 {
			t.Fatalf("%s %s: %d %s", req.Method, req.URL, rec.Code, rec.Body.String())
		}
		return rec.Body.Bytes()
	}
	type keeps struct {
		Keep          models.RecordingKeep  `json:"keep"`
		EffectiveKeep *models.RecordingKeep `json:"effectiveKeep"`
	}
	check := func(name string, got keeps, keep, effective models.RecordingKeep) {
		t.Helper()
		if got.Keep != keep || got.EffectiveKeep == nil || *got.EffectiveKeep != effective {
			t.Errorf("%s: keep %+v effective %+v, want %+v and %+v", name, got.Keep, got.EffectiveKeep, keep, effective)
		}
	}
	decodeAs := func(raw []byte, v any) {
		t.Helper()
		if err := json.Unmarshal(raw, v); err != nil {
			t.Fatal(err)
		}
	}

	var list struct {
		Recordings []keeps `json:"recordings"`
	}
	decodeAs(serve(h.List, asMaster(httptest.NewRequest(http.MethodGet, "/api/live/recordings", nil))), &list)
	if len(list.Recordings) != 1 {
		t.Fatalf("recordings = %+v", list.Recordings)
	}
	check("list", list.Recordings[0], keepDefault, latest3)

	var one keeps
	decodeAs(serve(h.Get, mux.SetURLVars(asMaster(httptest.NewRequest(http.MethodGet, "/", nil)), map[string]string{"recordingID": "rec-1"})), &one)
	check("get", one, keepDefault, latest3)
	one = keeps{}
	decodeAs(patchRecording(h, asMaster(httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(`{"protected":true}`)))).Body.Bytes(), &one)
	check("patch", one, keepDefault, latest3)

	var ruleList struct {
		Rules []keeps `json:"rules"`
	}
	decodeAs(serve(h.ListRules, asMaster(httptest.NewRequest(http.MethodGet, "/api/live/recording-rules?profileId=profile-1", nil))), &ruleList)
	if len(ruleList.Rules) != 1 {
		t.Fatalf("rules = %+v", ruleList.Rules)
	}
	check("rules", ruleList.Rules[0], keepDefault, latest3)

	var created keeps
	decodeAs(serve(h.CreateRule, asMaster(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"profileId":"profile-1","matchType":"title","pattern":"New"}`)))), &created)
	check("created rule", created, keepDefault, latest3)
	created = keeps{}
	decodeAs(serve(h.CreateRule, asMaster(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"profileId":"profile-1","matchType":"title","pattern":"Own","keep":{"mode":"watched"}}`)))), &created)
	watched := models.RecordingKeep{Mode: models.RecordingKeepWatched}
	check("created rule with a keep", created, watched, watched)

	// Explicitly back to the default.
	var updated keeps
	req := mux.SetURLVars(asMaster(httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"keep":{"mode":"default"}}`))), map[string]string{"ruleID": "rule-1"})
	decodeAs(serve(h.UpdateRule, req), &updated)
	check("updated rule", updated, keepDefault, latest3)
	if got := rules.updates[len(rules.updates)-1].Keep; got == nil || *got != keepDefault {
		t.Fatalf("update sent %+v", got)
	}

	// The storage report names the default, also for accounts.
	rec := httptest.NewRecorder()
	h.Storage(rec, asAccount(httptest.NewRequest(http.MethodGet, "/api/live/recording-storage?profileId=profile-1", nil), "acct-1"))
	var usage models.RecordingStorage
	decodeAs(rec.Body.Bytes(), &usage)
	if usage.DefaultKeep != latest3 {
		t.Fatalf("storage default keep = %+v", usage.DefaultKeep)
	}

	// Without retention "default" reads as keep all.
	plain := NewRecordingsHandler(service, nil)
	one = keeps{}
	decodeAs(serve(plain.Get, mux.SetURLVars(asMaster(httptest.NewRequest(http.MethodGet, "/", nil)), map[string]string{"recordingID": "rec-1"})), &one)
	check("without retention", one, keepDefault, models.RecordingKeep{Mode: models.RecordingKeepAll})
}

// The settings save checks the recordings' default keep, keeps the saved one
// when a client leaves it out, and reports a change.
func TestSettingsSaveRecordingDefaultKeep(t *testing.T) {
	manager := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	if err := manager.Save(config.DefaultSettings()); err != nil {
		t.Fatal(err)
	}
	if loaded, _ := manager.Load(); loaded.Live.RecordingStorage.DefaultKeep != (config.RecordingKeepSetting{Mode: "all"}) {
		t.Fatalf("default = %+v", loaded.Live.RecordingStorage.DefaultKeep)
	}
	handler := NewSettingsHandler(manager)
	changes := 0
	handler.SetRecordingDefaultKeepChanged(func() { changes++ })
	put := func(keep any) int {
		t.Helper()
		current, err := manager.Load()
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(current)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		storage := payload["live"].(map[string]any)["recordingStorage"].(map[string]any)
		if keep == nil {
			delete(storage, "defaultKeep")
		} else {
			storage["defaultKeep"] = keep
		}
		body, _ := json.Marshal(payload)
		rec := httptest.NewRecorder()
		handler.PutSettings(rec, httptest.NewRequest(http.MethodPut, "/api/settings", bytes.NewReader(body)))
		return rec.Code
	}
	saved := func() config.RecordingKeepSetting {
		loaded, err := manager.Load()
		if err != nil {
			t.Fatal(err)
		}
		return loaded.Live.RecordingStorage.DefaultKeep
	}

	if code := put(map[string]any{"mode": " Latest ", "n": 5}); code != http.StatusOK || saved() != (config.RecordingKeepSetting{Mode: "latest", N: 5}) || changes != 1 {
		t.Fatalf("latest 5: %d %+v changes=%d", code, saved(), changes)
	}
	// Saving it again, or without it, changes nothing.
	if code := put(map[string]any{"mode": "latest", "n": 5}); code != http.StatusOK || changes != 1 {
		t.Fatalf("same again: %d changes=%d", code, changes)
	}
	if code := put(nil); code != http.StatusOK || saved() != (config.RecordingKeepSetting{Mode: "latest", N: 5}) || changes != 1 {
		t.Fatalf("left out: %d %+v changes=%d", code, saved(), changes)
	}
	// N means nothing for the other modes.
	if code := put(map[string]any{"mode": "watched", "n": 9}); code != http.StatusOK || saved() != (config.RecordingKeepSetting{Mode: "watched"}) || changes != 2 {
		t.Fatalf("watched: %d %+v changes=%d", code, saved(), changes)
	}
	for _, bad := range []map[string]any{
		{"mode": "default"}, {"mode": "latest", "n": 0}, {"mode": "days", "n": 1001}, {"mode": "forever"},
	} {
		if code := put(bad); code != http.StatusBadRequest {
			t.Errorf("%v: %d, want 400", bad, code)
		}
	}
	if saved() != (config.RecordingKeepSetting{Mode: "watched"}) || changes != 2 {
		t.Fatalf("an invalid default keep was saved: %+v changes=%d", saved(), changes)
	}
}

func TestPreviewDefaultKeep(t *testing.T) {
	h, _, _, _ := retentionHandler()
	get := func(req *http.Request) (int, models.RecordingKeepPreview) {
		rec := httptest.NewRecorder()
		h.PreviewDefaultKeep(rec, req)
		var preview models.RecordingKeepPreview
		_ = json.NewDecoder(rec.Body).Decode(&preview)
		return rec.Code, preview
	}
	const path = "/admin/api/live/recording-storage/default-keep-preview"
	if code, preview := get(asMaster(httptest.NewRequest(http.MethodGet, path+"?mode=%20Latest%20&n=3", nil))); code != http.StatusOK ||
		preview != (models.RecordingKeepPreview{Keep: models.RecordingKeep{Mode: models.RecordingKeepLatest, N: 3}, Recordings: 2, Bytes: 20}) {
		t.Fatalf("latest 3: %d %+v", code, preview)
	}
	if code, preview := get(asMaster(httptest.NewRequest(http.MethodGet, path+"?mode=all", nil))); code != http.StatusOK || preview.Recordings != 0 {
		t.Fatalf("all: %d %+v", code, preview)
	}
	for _, query := range []string{"?mode=default", "?mode=latest&n=0", "?mode=latest&n=x", "?mode=forever"} {
		if code, _ := get(asMaster(httptest.NewRequest(http.MethodGet, path+query, nil))); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", query, code)
		}
	}
	// The server's default is the administrator's to change.
	if code, _ := get(asAccount(httptest.NewRequest(http.MethodGet, path+"?mode=latest&n=3", nil), "acct-1")); code != http.StatusForbidden {
		t.Fatalf("account: %d, want 403", code)
	}
}
