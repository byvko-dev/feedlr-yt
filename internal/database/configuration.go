package database

import (
	"context"
	"time"

	"github.com/cufee/feedlr-yt/internal/database/models"
	"go.laravel.com/db"
)

type ConfigurationClient interface {
	GetConfiguration(ctx context.Context, id string) (*models.AppConfiguration, error)
	UpsertConfiguration(ctx context.Context, config models.AppConfiguration) error
}

func (c *postgresClient) GetConfiguration(ctx context.Context, key string) (*models.AppConfiguration, error) {
	return oneRecord(db.Table("app_configuration").Find[models.AppConfiguration](c.context(ctx), key))
}

func (c *postgresClient) UpsertConfiguration(ctx context.Context, config models.AppConfiguration) error {
	now := time.Now().UTC()
	_, err := db.Table("app_configuration").Upsert(c.context(ctx), []db.Values{{
		"id": config.ID, "data": config.Data, "version": config.Version, "created_at": now, "updated_at": now,
	}}, []string{"id"}, []string{"version", "data"})
	return err
}
