package database

import (
	"database/sql"
	"testing"

	"github.com/cufee/feedlr-yt/internal/database/models"
)

func TestConfigurationUpsertOnlyReplacesVersionAndData(t *testing.T) {
	c := newTestClient(t)
	ctx := t.Context()
	if config, err := c.GetConfiguration(ctx, "auth"); config != nil || err != sql.ErrNoRows {
		t.Fatalf("missing configuration: %+v, %v", config, err)
	}
	if err := c.UpsertConfiguration(ctx, models.AppConfiguration{ID: "auth", Version: 1, Data: []byte("first")}); err != nil {
		t.Fatal(err)
	}
	initial, err := c.GetConfiguration(ctx, "auth")
	if err != nil {
		t.Fatal(err)
	}
	if initial.Version != 1 || initial.CreatedAt.IsZero() || initial.UpdatedAt.IsZero() {
		t.Fatalf("initial configuration: %+v", initial)
	}
	if err := c.UpsertConfiguration(ctx, models.AppConfiguration{ID: "auth", Version: 2, Data: []byte("new\x00data")}); err != nil {
		t.Fatal(err)
	}
	stored, err := c.GetConfiguration(ctx, "auth")
	if err != nil {
		t.Fatal(err)
	}
	if stored.Version != 2 || string(stored.Data) != "new\x00data" || !stored.CreatedAt.Equal(initial.CreatedAt) ||
		!initial.UpdatedAt.Equal(stored.UpdatedAt) {
		t.Fatalf("initial %+v, stored %+v", initial, stored)
	}
}
