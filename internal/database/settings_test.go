package database

import (
	"testing"

	"github.com/cufee/feedlr-yt/internal/database/models"
)

func TestSettingsUpsertKeepsRecordAndOwner(t *testing.T) {
	c := newTestClient(t)
	ctx := t.Context()
	for _, user := range []string{"viewer", "other"} {
		if _, err := c.CreateUser(ctx, user, user); err != nil {
			t.Fatal(err)
		}
	}
	settings := &models.Setting{UserID: "viewer", Data: []byte(`{"PlayerVolume":100}`)}
	if err := c.UpsertSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	id := settings.ID
	settings.Data = []byte(`{"PlayerVolume":0}`)
	if err := c.UpsertSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertSettings(ctx, &models.Setting{ID: id, UserID: "other", Data: []byte(`{}`)}); err == nil {
		t.Fatal("upsert allowed another user to take over settings")
	}
	stored, err := c.GetUserSettings(ctx, "viewer")
	if err != nil {
		t.Fatal(err)
	}
	if id == "" || stored.ID != id || string(stored.Data) != `{"PlayerVolume":0}` {
		t.Fatalf("updated settings: %+v", stored)
	}
}
