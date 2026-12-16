package database

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/cufee/feedlr-yt/internal/database/models"
	"go.laravel.com/db"
)

type ConfigurationClient interface {
	CreateConfiguration(ctx context.Context, key string, value []byte) (*models.AppConfiguration, error)
	GetConfiguration(ctx context.Context, id string) (*models.AppConfiguration, error)
	UpdateConfiguration(ctx context.Context, config *models.AppConfiguration) error
	UpsertConfiguration(ctx context.Context, config *models.AppConfiguration) (*models.AppConfiguration, error)
}

func (c *postgresClient) GetConfiguration(ctx context.Context, key string) (*models.AppConfiguration, error) {
	return oneRecord(db.Table("app_configuration").Find[models.AppConfiguration](c.context(ctx), key))
}

func (c *postgresClient) UpdateConfiguration(ctx context.Context, config *models.AppConfiguration) error {
	config.UpdatedAt = time.Now().UTC()
	_, err := db.Table("app_configuration").WhereEq("id", config.ID).Update(c.context(ctx), db.Values{
		"data": config.Data, "version": config.Version,
	})
	return err
}

func (c *postgresClient) UpsertConfiguration(ctx context.Context, config *models.AppConfiguration) (*models.AppConfiguration, error) {
	if config == nil {
		return nil, errors.New("no app_configuration provided for upsert")
	}
	// On conflict only data and version change. Return the persisted timestamps in the same statement.
	now := time.Now().UTC()
	err := db.SelectOneInto(c.context(ctx), config, `
		INSERT INTO app_configuration (id, created_at, updated_at, version, data) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET version = excluded.version, data = excluded.data
		RETURNING *`, config.ID, cmp.Or(config.CreatedAt, now), now, config.Version, config.Data)
	if err != nil {
		return nil, err
	}
	return config, nil
}

func (c *postgresClient) CreateConfiguration(ctx context.Context, key string, value []byte) (*models.AppConfiguration, error) {
	now := time.Now().UTC()
	return oneRecord(db.Table("app_configuration").InsertReturning[models.AppConfiguration](c.context(ctx), db.Values{
		"id": key, "data": value, "version": 1, "created_at": now, "updated_at": now,
	}))
}
