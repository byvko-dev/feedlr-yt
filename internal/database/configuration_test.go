package database

import (
	"testing"

	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/matryer/is"
)

func TestConfigurationUpsertOnlyReplacesVersionAndData(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	c := newTestClient(t)
	_, err := c.GetConfiguration(ctx, "auth")
	is.True(IsErrNotFound(err))
	is.NoErr(c.UpsertConfiguration(ctx, models.AppConfiguration{ID: "auth", Version: 1, Data: []byte("first")}))
	initial, err := c.GetConfiguration(ctx, "auth")
	is.NoErr(err)
	is.NoErr(c.UpsertConfiguration(ctx, models.AppConfiguration{ID: "auth", Version: 2, Data: []byte("new\x00data")}))
	stored, err := c.GetConfiguration(ctx, "auth")
	is.NoErr(err)
	is.True(stored.Version == 2 && string(stored.Data) == "new\x00data")
	is.True(stored.CreatedAt.Equal(initial.CreatedAt) && stored.UpdatedAt.Equal(initial.UpdatedAt))
}
