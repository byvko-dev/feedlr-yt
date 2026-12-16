package database

import (
	"testing"

	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/matryer/is"
)

func TestSettingsUpsertKeepsRecordAndOwner(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	c := newTestClient(t)
	for _, user := range []string{"viewer", "other"} {
		_, err := c.CreateUser(ctx, user, user)
		is.NoErr(err)
	}
	settings := &models.Setting{UserID: "viewer", Data: []byte(`{"PlayerVolume":100}`)}
	is.NoErr(c.UpsertSettings(ctx, settings))
	id := settings.ID
	settings.Data = []byte(`{"PlayerVolume":0}`)
	is.NoErr(c.UpsertSettings(ctx, settings))
	if err := c.UpsertSettings(ctx, &models.Setting{ID: id, UserID: "other", Data: []byte(`{}`)}); err == nil {
		t.Fatal("upsert allowed another user to take over settings")
	}
	stored, err := c.GetUserSettings(ctx, "viewer")
	is.NoErr(err)
	is.Equal(stored.ID, id)
	is.Equal(string(stored.Data), `{"PlayerVolume":0}`)
	_, err = c.GetUserSettings(ctx, "other")
	is.True(IsErrNotFound(err))
}
