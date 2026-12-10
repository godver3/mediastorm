package datastore

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"novastream/models"
)

func TestStoredKeep(t *testing.T) {
	keepDefault := models.RecordingKeep{Mode: models.RecordingKeepDefault}
	keepAll := models.RecordingKeep{Mode: models.RecordingKeepAll}
	if got := storedKeep(models.RecordingKeep{}); got != keepAll {
		t.Errorf("recording without a keep stored as %+v", got)
	}
	if got := storedRuleKeep(models.RecordingKeep{}); got != keepDefault {
		t.Errorf("rule without a keep stored as %+v", got)
	}
	if got := storedKeep(models.RecordingKeep{Mode: models.RecordingKeepDefault, N: 4}); got != keepDefault {
		t.Errorf("default keep stored as %+v", got)
	}
	if got := storedRecordingKeep(models.Recording{Keep: keepDefault}); got != keepAll {
		t.Errorf("single recording with the default stored as %+v", got)
	}
	if got := storedRecordingKeep(models.Recording{Keep: keepDefault, KeepGroup: "r"}); got != keepDefault {
		t.Errorf("rule recording with the default stored as %+v", got)
	}
	latest := models.RecordingKeep{Mode: models.RecordingKeepLatest, N: 4}
	if got := storedRuleKeep(latest); got != latest {
		t.Errorf("latest stored as %+v", got)
	}
}

// TestRecordingRetentionPostgres runs the retention migration and repository
// against an isolated schema of a real PostgreSQL database; set
// RECORDING_RETENTION_TEST_DB_URL to enable it.
func TestRecordingRetentionPostgres(t *testing.T) {
	dsn := os.Getenv("RECORDING_RETENTION_TEST_DB_URL")
	if dsn == "" {
		t.Skip("set RECORDING_RETENTION_TEST_DB_URL to a disposable PostgreSQL database")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := "recording_retention_test_" + uuid.NewString()[:8]
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(ctx, "DROP SCHEMA "+quoted+" CASCADE")
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}

	// The migration: from 078 with a rule's recording its owner watched.
	if err := runMigrations(ctx, pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	db := stdlib.OpenDBFromPool(pool)
	defer db.Close()
	if err := goose.DownToContext(ctx, db, "migrations", 78); err != nil {
		t.Fatalf("down to 078: %v", err)
	}
	var hasColumn bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'recordings' AND column_name = 'keep_mode')`).Scan(&hasColumn); err != nil || hasColumn {
		t.Fatalf("down migration left keep_mode: %v %v", hasColumn, err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	exec(`INSERT INTO accounts(id,username,password_hash) VALUES ('acct','acct','x')`)
	exec(`INSERT INTO users(id,account_id,name) VALUES ('p1','acct','One'),('p2','acct','Two')`)
	exec(`INSERT INTO recording_rules(id,user_id,match_type,pattern) VALUES ('old-rule','p1','title','News')`)
	exec(`INSERT INTO recordings(id,user_id,type,status,start_at,end_at,rule_id,output_path)
		VALUES ('old-rec','p1','epg','completed',$1,$2,'old-rule','/rec/p1/News [old-rec].ts')`, now.Add(-48*time.Hour), now.Add(-47*time.Hour))
	exec(`INSERT INTO recordings(id,user_id,type,status,start_at,end_at,output_path)
		VALUES ('old-single','p1','time_block','completed',$1,$2,'/rec/p1/old-single.ts')`, now.Add(-48*time.Hour), now.Add(-47*time.Hour))
	exec(`INSERT INTO playback_progress(user_id,item_key,media_type,item_id,percent_watched,updated_at)
		VALUES ('p1','movie:x','movie','recording:old-rec/News [old-rec].ts',95,$1)`, now.Add(-30*time.Hour))
	if err := runMigrations(ctx, pool); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if err := runMigrations(ctx, pool); err != nil {
		t.Fatalf("idempotent rerun: %v", err)
	}

	repo := &pgRecordingRepo{pool: pool}
	migrated, err := repo.Get(ctx, "old-rec")
	if err != nil || migrated == nil {
		t.Fatalf("migrated recording: %v", err)
	}
	// Existing rules and their recordings follow the server's default keep
	// (which starts as keep all); single recordings keep all.
	keepDefault := models.RecordingKeep{Mode: models.RecordingKeepDefault}
	if migrated.Keep != keepDefault || migrated.KeepGroup != "old-rule" || migrated.Protected ||
		migrated.WatchedAt == nil || migrated.LastPlayedAt != nil {
		t.Fatalf("migrated recording = keep %+v group %q protected %v watched %v played %v",
			migrated.Keep, migrated.KeepGroup, migrated.Protected, migrated.WatchedAt, migrated.LastPlayedAt)
	}
	if rule, err := repo.GetRule(ctx, "old-rule"); err != nil || rule == nil || rule.Keep != keepDefault {
		t.Fatalf("migrated rule = %+v %v", rule, err)
	}
	if single, err := repo.Get(ctx, "old-single"); err != nil || single == nil || single.Keep != (models.RecordingKeep{Mode: models.RecordingKeepAll}) || single.KeepGroup != "" {
		t.Fatalf("migrated single recording = %+v %v", single, err)
	}
	// Rules written without a keep get the default, recordings keep all.
	exec(`INSERT INTO recording_rules(id,user_id,match_type,pattern) VALUES ('raw-rule','p1','title','Raw')`)
	if rule, err := repo.GetRule(ctx, "raw-rule"); err != nil || rule == nil || rule.Keep != keepDefault {
		t.Fatalf("rule without a keep = %+v %v", rule, err)
	}
	exec(`DELETE FROM recording_rules WHERE id = 'raw-rule'`)
	// The default round-trips.
	defaultRule := &models.RecordingRule{ID: "default-rule", UserID: "p1", MatchType: models.RecordingRuleMatchTitle, Pattern: "Default",
		Enabled: true, Keep: keepDefault, CreatedAt: now, UpdatedAt: now}
	if err := repo.CreateRule(ctx, defaultRule); err != nil {
		t.Fatal(err)
	}
	defaultAiring := &models.Recording{ID: "default-airing", UserID: "p1", RuleID: "default-rule", ScheduleKey: "d:1", Type: models.RecordingTypeEPG,
		Status: models.RecordingStatusPending, StartAt: now.Add(time.Hour), EndAt: now.Add(2 * time.Hour),
		Keep: keepDefault, KeepGroup: "default-rule", CreatedAt: now, UpdatedAt: now}
	if created, err := repo.CreateScheduledRecordingIfAbsent(ctx, defaultAiring); err != nil || !created {
		t.Fatalf("schedule a default airing: %v %v", created, err)
	}
	if got, _ := repo.GetRule(ctx, "default-rule"); got == nil || got.Keep != keepDefault {
		t.Fatalf("default rule = %+v", got)
	}
	if got, _ := repo.Get(ctx, "default-airing"); got == nil || got.Keep != keepDefault {
		t.Fatalf("default airing = %+v", got)
	}
	if n, err := repo.ApplyRuleKeep(ctx, "default-rule", models.RecordingKeep{Mode: models.RecordingKeepSpace}); err != nil || n != 1 {
		t.Fatalf("apply explicit keep: %d %v", n, err)
	}
	if n, err := repo.ApplyRuleKeep(ctx, "default-rule", keepDefault); err != nil || n != 1 {
		t.Fatalf("apply the default keep again: %d %v", n, err)
	}
	if got, _ := repo.Get(ctx, "default-airing"); got == nil || got.Keep != keepDefault {
		t.Fatalf("default airing after re-applying = %+v", got)
	}
	exec(`DELETE FROM recordings WHERE id = 'default-airing'`)
	exec(`DELETE FROM recording_rules WHERE id = 'default-rule'`)

	// Round trips.
	rule := &models.RecordingRule{ID: "rule", UserID: "p1", MatchType: models.RecordingRuleMatchTitle, Pattern: "Show", Enabled: true,
		Keep: models.RecordingKeep{Mode: models.RecordingKeepLatest, N: 3}, CreatedAt: now, UpdatedAt: now}
	if err := repo.CreateRule(ctx, rule); err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.GetRule(ctx, "rule"); got == nil || got.Keep != rule.Keep {
		t.Fatalf("rule keep = %+v", got)
	}
	rule.Keep = models.RecordingKeep{Mode: models.RecordingKeepDays, N: 14}
	if err := repo.UpdateRule(ctx, rule); err != nil {
		t.Fatal(err)
	}
	if rules, _ := repo.ListRules(ctx, "p1", false, false); len(rules) != 2 {
		t.Fatalf("rules = %+v", rules)
	} else {
		for _, r := range rules {
			if r.ID == "rule" && r.Keep != rule.Keep {
				t.Fatalf("updated rule keep = %+v", r.Keep)
			}
		}
	}
	airing := &models.Recording{ID: "airing", UserID: "p1", RuleID: "rule", ScheduleKey: "one:1", Type: models.RecordingTypeEPG,
		Status: models.RecordingStatusPending, StartAt: now.Add(time.Hour), EndAt: now.Add(2 * time.Hour),
		Keep: rule.Keep, KeepGroup: "rule", CreatedAt: now, UpdatedAt: now}
	if created, err := repo.CreateScheduledRecordingIfAbsent(ctx, airing); err != nil || !created {
		t.Fatalf("schedule: %v %v", created, err)
	}
	// The rule's keep changes before the next expansion refreshes the airing.
	airing.ID, airing.Keep = "airing-again", models.RecordingKeep{Mode: models.RecordingKeepWatched}
	if _, err := repo.CreateScheduledRecordingIfAbsent(ctx, airing); err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.Get(ctx, "airing"); got == nil || got.Keep.Mode != models.RecordingKeepWatched || got.KeepGroup != "rule" {
		t.Fatalf("scheduled airing = %+v", got)
	}
	watched := now.Add(-time.Hour)
	single := &models.Recording{ID: "single", UserID: "p1", Type: models.RecordingTypeTimeBlock, Status: models.RecordingStatusCompleted,
		StartAt: now.Add(-3 * time.Hour), EndAt: now.Add(-2 * time.Hour), OutputPath: "/rec/p1/single.ts",
		Protected: true, WatchedAt: &watched, LastPlayedAt: &watched, CreatedAt: now, UpdatedAt: now}
	if err := repo.Create(ctx, single); err != nil {
		t.Fatal(err)
	}
	got, _ := repo.Get(ctx, "single")
	if got == nil || got.Keep.Mode != models.RecordingKeepAll || !got.Protected || got.WatchedAt == nil || !got.WatchedAt.Equal(watched) ||
		got.LastPlayedAt == nil || got.KeepGroup != "" {
		t.Fatalf("single recording = %+v", got)
	}

	// Update writes its fixed columns only: a stale copy keeps retention.
	stale := *got
	stale.Protected, stale.WatchedAt, stale.LastPlayedAt, stale.Keep = false, nil, nil, models.RecordingKeep{Mode: models.RecordingKeepSpace}
	stale.Title = "renamed"
	if err := repo.Update(ctx, &stale); err != nil {
		t.Fatal(err)
	}
	if after, _ := repo.Get(ctx, "single"); after.Title != "renamed" || !after.Protected || after.WatchedAt == nil ||
		after.LastPlayedAt == nil || after.Keep.Mode != models.RecordingKeepAll {
		t.Fatalf("Update overwrote retention: %+v", after)
	}

	// Protection, playback, watched.
	if err := repo.SetProtected(ctx, "single", false); err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.NotePlayback(ctx, "single", "p2", now, true); err != nil || ok {
		t.Fatalf("another profile's playback noted: %v %v", ok, err)
	}
	if err := repo.ClearWatched(ctx, "single"); err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.NotePlayback(ctx, "single", "p1", now, true); err != nil || !ok {
		t.Fatalf("owner's playback: %v %v", ok, err)
	}
	later := now.Add(time.Hour)
	if _, err := repo.NotePlayback(ctx, "single", "p1", later, true); err != nil {
		t.Fatal(err)
	}
	if after, _ := repo.Get(ctx, "single"); after.Protected || after.WatchedAt == nil || !after.WatchedAt.Equal(now) || !after.LastPlayedAt.Equal(later) {
		t.Fatalf("after playback: protected %v watched %v played %v", after.Protected, after.WatchedAt, after.LastPlayedAt)
	}
	if err := repo.ClearWatched(ctx, "single"); err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkWatched(ctx, "single", later); err != nil {
		t.Fatal(err)
	}
	if after, _ := repo.Get(ctx, "single"); after.WatchedAt == nil || !after.WatchedAt.Equal(later) {
		t.Fatalf("marked watched = %v", after.WatchedAt)
	}
	// A recording still to finish is played but never watched.
	if ok, err := repo.NotePlayback(ctx, "airing", "p1", later, true); err != nil || !ok {
		t.Fatalf("playback of a scheduled recording: %v %v", ok, err)
	}
	if after, _ := repo.Get(ctx, "airing"); after.WatchedAt != nil || after.LastPlayedAt == nil {
		t.Fatalf("unfinished recording: watched %v played %v", after.WatchedAt, after.LastPlayedAt)
	}

	// The rule's keep reaches its group, also after the rule is gone.
	done := &models.Recording{ID: "done", UserID: "p1", RuleID: "rule", ScheduleKey: "one:0", Type: models.RecordingTypeEPG,
		Status: models.RecordingStatusCompleted, StartAt: now.Add(-5 * time.Hour), EndAt: now.Add(-4 * time.Hour),
		OutputPath: "/rec/p1/done.ts", Keep: rule.Keep, KeepGroup: "rule", CreatedAt: now, UpdatedAt: now}
	if err := repo.Create(ctx, done); err != nil {
		t.Fatal(err)
	}
	if n, err := repo.ApplyRuleKeep(ctx, "rule", models.RecordingKeep{Mode: models.RecordingKeepLatest, N: 2}); err != nil || n != 2 {
		t.Fatalf("apply rule keep: %d %v", n, err)
	}
	if err := repo.CancelPendingRuleRecordings(ctx, "rule", now); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteRule(ctx, "rule"); err != nil {
		t.Fatal(err)
	}
	if after, _ := repo.Get(ctx, "done"); after.RuleID != "" || after.KeepGroup != "rule" || after.Keep != (models.RecordingKeep{Mode: models.RecordingKeepLatest, N: 2}) {
		t.Fatalf("after the rule was deleted: rule %q group %q keep %+v", after.RuleID, after.KeepGroup, after.Keep)
	}

	candidates, err := repo.ListRetentionCandidates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, c := range candidates {
		ids[c.ID] = true
	}
	if len(candidates) != 4 || !ids["old-rec"] || !ids["old-single"] || !ids["single"] || !ids["done"] {
		t.Fatalf("retention candidates = %v (want those with a file)", ids)
	}

	// The CHECK constraints.
	for _, bad := range []string{
		`UPDATE recordings SET keep_mode = 'forever' WHERE id = 'single'`,
		`UPDATE recordings SET keep_n = 1001 WHERE id = 'single'`,
		`UPDATE recording_rules SET keep_n = -1 WHERE id = 'old-rule'`,
		`UPDATE recording_rules SET keep_mode = '' WHERE id = 'old-rule'`,
		// Only a rule's recordings (with a keep group) follow the default.
		`UPDATE recordings SET keep_mode = 'default' WHERE id = 'single'`,
	} {
		if _, err := pool.Exec(ctx, bad); err == nil {
			t.Errorf("%s: accepted", bad)
		}
	}
	exec(`UPDATE recordings SET keep_mode = 'default' WHERE id = 'done'`)
	exec(`UPDATE recording_rules SET keep_mode = 'all' WHERE id = 'old-rule'`)
	exec(`UPDATE recording_rules SET keep_mode = 'default' WHERE id = 'old-rule'`)
	// A single recording given the default is stored keeping all.
	defaultSingle := &models.Recording{ID: "default-single", UserID: "p1", Type: models.RecordingTypeTimeBlock, Status: models.RecordingStatusPending,
		StartAt: now.Add(time.Hour), EndAt: now.Add(2 * time.Hour), Keep: keepDefault, CreatedAt: now, UpdatedAt: now}
	if err := repo.Create(ctx, defaultSingle); err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.Get(ctx, "default-single"); got == nil || got.Keep != (models.RecordingKeep{Mode: models.RecordingKeepAll}) {
		t.Fatalf("single recording with the default = %+v", got)
	}
}
