package mock

import (
	"context"
	"database/sql"

	"github.com/cufee/feedlr-yt/internal/database/models"
)

type AuthStore struct {
	current *models.AppConfiguration
}

func (s *AuthStore) GetConfiguration(ctx context.Context, id string) (*models.AppConfiguration, error) {
	if s.current == nil {
		return nil, sql.ErrNoRows
	}
	return s.current, nil
}

func (s *AuthStore) UpsertConfiguration(ctx context.Context, config models.AppConfiguration) error {
	s.current = &config
	return nil
}
