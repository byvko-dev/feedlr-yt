package database

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/cufee/feedlr-yt/internal/database/models"
	"go.laravel.com/db"
	"go.laravel.com/model"
)

var ErrUsernameNotAvailable = errors.New("username taken")

type UsersClient interface {
	CreateUser(ctx context.Context, userID string, username string) (*models.User, error)
	GetUser(ctx context.Context, id string) (*models.User, error)
	FindUser(ctx context.Context, username string) (*models.User, error)

	GetUserPasskeys(ctx context.Context, userID string) ([]*models.Passkey, error)
	SaveUserPasskey(ctx context.Context, key *models.Passkey) error
}

// Keep the client contract of a nil pointer and sql.ErrNoRows for missing records.
func oneRecord[T any](record T, err error) (*T, error) {
	if db.IsNotFound(err) {
		return nil, sql.ErrNoRows
	}
	if err != nil {
		return nil, err
	}
	return &record, nil
}

func (c *postgresClient) GetUser(ctx context.Context, id string) (*models.User, error) {
	return oneRecord(model.Query[models.User]().Find(c.context(ctx), id))
}

func (c *postgresClient) FindUser(ctx context.Context, username string) (*models.User, error) {
	user, err := model.Query[models.User]().WhereRaw("lower(username) = ?", strings.ToLower(username)).Sole(c.context(ctx))
	if _, multiple := errors.AsType[*db.MultipleRowsError](err); multiple {
		return nil, errors.New("multiple users found")
	}
	return oneRecord(user, err)
}

func (c *postgresClient) CreateUser(ctx context.Context, userID string, username string) (*models.User, error) {
	_, err := c.FindUser(ctx, username)
	if !IsErrNotFound(err) {
		return nil, ErrUsernameNotAvailable
	}

	return insertUser(c.context(ctx), userID, username)
}

func insertUser(ctx context.Context, id, username string) (*models.User, error) {
	user := &models.User{ID: ensureID(id), Username: username}
	if err := model.Create(ctx, user); err != nil {
		return nil, err
	}
	return user, nil
}

func (c *postgresClient) GetUserPasskeys(ctx context.Context, userID string) ([]*models.Passkey, error) {
	return pointers(model.Query[models.Passkey]().WhereEq("user_id", userID).Get(c.context(ctx)))
}

func insertPasskey(ctx context.Context, key *models.Passkey) error {
	key.ID = ensureID(key.ID)
	return model.Create(ctx, key)
}

func (c *postgresClient) SaveUserPasskey(ctx context.Context, key *models.Passkey) error {
	if key.ID == "" {
		return insertPasskey(c.context(ctx), key)
	}
	key.UpdatedAt = time.Now().UTC()
	updated, err := db.Table("passkeys").WhereEq("id", key.ID).Update(c.context(ctx), db.Values{
		"data": key.Data, "label": key.Label, "updated_at": key.UpdatedAt,
	})
	if err != nil {
		return err
	}
	if updated == 0 {
		return sql.ErrNoRows
	}
	return nil
}
