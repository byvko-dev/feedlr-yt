package database

import (
	"database/sql"
	"testing"

	"github.com/cufee/feedlr-yt/internal/database/models"
)

func TestConfigurationUpsertReturnsPersistedRecord(t *testing.T) {
	c := newTestClient(t)
	ctx := t.Context()
	if config, err := c.GetConfiguration(ctx, "auth"); config != nil || err != sql.ErrNoRows {
		t.Fatalf("missing configuration: %+v, %v", config, err)
	}
	initial, err := c.CreateConfiguration(ctx, "auth", []byte("first"))
	if err != nil {
		t.Fatal(err)
	}
	if initial.Version != 1 || initial.CreatedAt.IsZero() || initial.UpdatedAt.IsZero() {
		t.Fatalf("initial configuration: %+v", initial)
	}
	updated, err := c.UpsertConfiguration(ctx, &models.AppConfiguration{ID: "auth", Version: 2, Data: []byte("new\x00data")})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := c.GetConfiguration(ctx, "auth")
	if err != nil {
		t.Fatal(err)
	}
	if stored.Version != 2 || string(stored.Data) != "new\x00data" || !stored.CreatedAt.Equal(initial.CreatedAt) ||
		!updated.CreatedAt.Equal(stored.CreatedAt) || !updated.UpdatedAt.Equal(stored.UpdatedAt) {
		t.Fatalf("upsert returned %+v, stored %+v", updated, stored)
	}
}
