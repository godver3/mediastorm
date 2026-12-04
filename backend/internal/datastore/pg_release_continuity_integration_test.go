package datastore

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestReleaseContinuityRepoIntegration runs the migrations against a real
// database and exercises the Prefer Same Release store. Set
// RELEASE_CONTINUITY_TEST_DB_URL to an empty, disposable database to run it.
func TestReleaseContinuityRepoIntegration(t *testing.T) {
	dsn := os.Getenv("RELEASE_CONTINUITY_TEST_DB_URL")
	if dsn == "" {
		t.Skip("set RELEASE_CONTINUITY_TEST_DB_URL to run against Postgres")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := runMigrations(ctx, pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	_, _ = pool.Exec(ctx, `DELETE FROM release_continuity`)
	repo := &pgReleaseContinuityRepo{pool: pool}

	base := time.Now().UTC().Truncate(time.Millisecond)
	put := func(user, title, release string, at time.Time) {
		t.Helper()
		if err := repo.Put(ctx, ReleaseContinuityRecord{UserID: user, TitleID: title, ReleaseTitle: release, RecordedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	put("u1", "tv:1", "A-GRP", base)
	put("u1", "tv:1", "B-GRP", base.Add(time.Second))
	put("u1", "tv:1", "STALE-GRP", base) // older write must not win
	put("u1", "tv:2", "C-GRP", base.Add(2*time.Second))
	put("u2", "tv:1", "D-GRP", base.Add(3*time.Second))

	rows, err := repo.ListRecent(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 || rows[0].ReleaseTitle != "D-GRP" {
		t.Fatalf("rows = %+v", rows)
	}
	for _, r := range rows {
		if r.UserID == "u1" && r.TitleID == "tv:1" && r.ReleaseTitle != "B-GRP" {
			t.Fatalf("u1/tv:1 = %q, want B-GRP", r.ReleaseTitle)
		}
	}
	if limited, _ := repo.ListRecent(ctx, 1); len(limited) != 1 {
		t.Fatalf("limit ignored: %d rows", len(limited))
	}

	n, err := repo.PruneOldest(ctx, 2)
	if err != nil || n != 1 {
		t.Fatalf("prune removed %d, err %v; want 1", n, err)
	}
	rows, _ = repo.ListRecent(ctx, 10)
	for _, r := range rows {
		if r.TitleID == "tv:1" && r.UserID == "u1" {
			t.Fatal("oldest record survived prune")
		}
	}
}
