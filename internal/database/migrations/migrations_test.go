package migrations

import (
	"path/filepath"
	"testing"

	"github.com/cufee/feedlr-yt/internal/database/dbtest"
	"go.laravel.com/db"
	"go.laravel.com/db/postgres"
)

func TestRegisteredSQL(t *testing.T) {
	files, err := filepath.Glob("*.sql")
	if err != nil || len(files) != len(All) {
		t.Fatalf("SQL migrations %v do not match %d Laravel migrations: %v", files, len(All), err)
	}
	for i, name := range files {
		if All[i].Name+".sql" != name {
			t.Errorf("expected %s in migrations.All, got %s", name, All[i].Name)
		}
	}
}

func testMigrator(t *testing.T) db.Migrator {
	t.Helper()
	conn, err := db.Open(db.Config{URL: dbtest.URL(t)}, postgres.Driver)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return db.Migrator{DB: conn, Migrations: All}
}

func TestAdoptExistingSchema(t *testing.T) {
	for _, version := range []string{"baseline", "latest"} {
		t.Run(version, func(t *testing.T) {
			// dbtest applies the same SQL files as Atlas without a Laravel history.
			m := testMigrator(t)
			ctx := m.DB.Context(t.Context())
			if version == "baseline" {
				if err := m.DB.Schema().DropAllTables(ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := db.Unprepared(ctx, baselineSQL); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.Exec(ctx, `INSERT INTO users (id, created_at, updated_at, username) VALUES ('existing', now(), now(), 'alice')`); err != nil {
				t.Fatal(err)
			}
			if n, err := m.Migrate(ctx); err != nil || n != len(All) {
				t.Fatalf("adopting schema: recorded %d migrations: %v", n, err)
			}
			if name, err := db.SelectOne[string](ctx, `SELECT username FROM users WHERE id = 'existing'`); err != nil || name != "alice" {
				t.Fatalf("existing user not preserved: %q, %v", name, err)
			}
			if _, err := db.Exec(ctx, `SELECT owner_id FROM youtube_tv_sync_accounts LIMIT 0`); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestFreshSchema(t *testing.T) {
	m := testMigrator(t)
	ctx := m.DB.Context(t.Context())
	if n, err := m.Fresh(ctx); err != nil || n != len(All) {
		t.Fatalf("fresh schema: applied %d migrations: %v", n, err)
	}
	if _, err := db.Exec(ctx, `SELECT users.id, playback_sessions.id FROM users, playback_sessions LIMIT 0`); err != nil {
		t.Fatal(err)
	}
	if n, err := m.Migrate(ctx); err != nil || n != 0 {
		t.Fatalf("second run: applied %d migrations: %v", n, err)
	}
}

func TestIncompleteSchemaNotRecorded(t *testing.T) {
	m := testMigrator(t)
	ctx := m.DB.Context(t.Context())
	// Retry adoption as an operator restores first the missing table, then the lease column.
	for _, ddl := range []string{
		`ALTER TABLE playback_sessions RENAME TO incomplete`,
		`ALTER TABLE incomplete RENAME TO playback_sessions; ALTER TABLE youtube_tv_sync_accounts RENAME owner_id TO missing_owner`,
	} {
		if _, err := db.Unprepared(ctx, ddl); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Migrate(ctx); err == nil {
			t.Fatalf("adopted incomplete schema after %s", ddl)
		}
		if n, err := db.Table("migrations").Count(ctx); err != nil || n != 1 {
			t.Fatalf("expected only baseline in migration history, got %d rows: %v", n, err)
		}
	}
	if _, err := db.Exec(ctx, `ALTER TABLE youtube_tv_sync_accounts RENAME missing_owner TO owner_id`); err != nil {
		t.Fatal(err)
	}
	if n, err := m.Migrate(ctx); err != nil || n != len(All)-1 {
		t.Fatalf("resuming adoption: recorded %d migrations: %v", n, err)
	}
}
