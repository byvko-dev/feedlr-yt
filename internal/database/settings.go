package database

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/cufee/feedlr-yt/internal/database/models"
	"go.laravel.com/db"
)

type SettingsClient interface {
	GetUserSettings(ctx context.Context, userID string) (*models.Setting, error)
	UpsertSettings(ctx context.Context, settings *models.Setting) error
}

func (c *postgresClient) GetUserSettings(ctx context.Context, userID string) (*models.Setting, error) {
	return oneRecord(db.Table("settings").WhereEq("user_id", userID).First[models.Setting](c.context(ctx)))
}

func (c *postgresClient) UpsertSettings(ctx context.Context, settings *models.Setting) error {
	if settings == nil {
		return errors.New("no settings provided for upsert")
	}
	settings.ID = ensureID(settings.ID)
	settings.UpdatedAt = time.Now().UTC()
	settings.CreatedAt = cmp.Or(settings.CreatedAt, settings.UpdatedAt)
	_, err := db.Table("settings").Upsert(c.context(ctx), []db.Values{{
		"id": settings.ID, "user_id": settings.UserID, "data": settings.Data,
		"created_at": settings.CreatedAt, "updated_at": settings.UpdatedAt,
	}}, []string{"id", "user_id"}, nil)
	return err
}
