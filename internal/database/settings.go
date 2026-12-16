package database

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/cufee/feedlr-yt/internal/database/models"
	"go.laravel.com/model"
)

type SettingsClient interface {
	GetUserSettings(ctx context.Context, userID string) (*models.Setting, error)
	GetOrCreateUserSettings(ctx context.Context, userID string, defaults []byte) (*models.Setting, error)
	UpsertSettings(ctx context.Context, settings *models.Setting) error
}

func (c *postgresClient) GetUserSettings(ctx context.Context, userID string) (*models.Setting, error) {
	return oneRecord(model.Query[models.Setting]().WhereEq("user_id", userID).First(c.context(ctx)))
}

func (c *postgresClient) UpsertSettings(ctx context.Context, settings *models.Setting) error {
	if settings == nil {
		return errors.New("no settings provided for upsert")
	}
	settings.ID = ensureID(settings.ID)
	settings.UpdatedAt = time.Now().UTC()
	settings.CreatedAt = cmp.Or(settings.CreatedAt, settings.UpdatedAt)
	_, err := model.Upsert(c.context(ctx), []models.Setting{*settings}, []string{"id", "user_id"}, "data", "created_at", "updated_at")
	return err
}
