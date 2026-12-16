package database

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/cufee/feedlr-yt/internal/database/models"
	"go.laravel.com/db"
)

var ErrUsernameNotAvailable = errors.New("username taken")

type UsersClient interface {
	CreateUser(ctx context.Context, userID string, username string) (*models.User, error)
	GetUser(ctx context.Context, id string) (*models.User, error)
	FindUser(ctx context.Context, username string) (*models.User, error)
	UpdateUser(ctx context.Context, user *models.User) error

	GetUserPasskeys(ctx context.Context, userID string) ([]*models.Passkey, error)
	SaveUserPasskey(ctx context.Context, key *models.Passkey) error
	DeleteUserPasskey(ctx context.Context, userID string, id string) error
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
	return oneRecord(db.Table("users").Find[models.User](c.context(ctx), id))
}

func (c *postgresClient) FindUser(ctx context.Context, username string) (*models.User, error) {
	user, err := db.Table("users").WhereRaw("lower(username) = ?", strings.ToLower(username)).Sole[models.User](c.context(ctx))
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
	now := time.Now().UTC()
	return oneRecord(db.Table("users").InsertReturning[models.User](ctx, db.Values{
		"id": ensureID(id), "username": username, "created_at": now, "updated_at": now,
	}))
}

func (c *postgresClient) UpdateUser(ctx context.Context, user *models.User) error {
	user.UpdatedAt = time.Now().UTC()
	_, err := db.Table("users").WhereEq("id", user.ID).Update(c.context(ctx), db.Values{
		"username": user.Username, "permissions": user.Permissions, "updated_at": user.UpdatedAt,
	})
	return err
}

func (c *postgresClient) GetUserPasskeys(ctx context.Context, userID string) ([]*models.Passkey, error) {
	return getPointers[models.Passkey](c.context(ctx), db.Table("passkeys").WhereEq("user_id", userID))
}

func insertPasskey(ctx context.Context, key *models.Passkey) error {
	now := time.Now().UTC()
	key.ID = ensureID(key.ID)
	key.CreatedAt = cmp.Or(key.CreatedAt, now)
	key.UpdatedAt = cmp.Or(key.UpdatedAt, now)
	return db.Table("passkeys").Insert(ctx, db.Values{
		"id": key.ID, "user_id": key.UserID, "data": key.Data, "label": key.Label,
		"created_at": key.CreatedAt, "updated_at": key.UpdatedAt,
	})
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

func (c *postgresClient) DeleteUserPasskey(ctx context.Context, userID, id string) error {
	deleted, err := db.Table("passkeys").WhereEq("id", id).WhereEq("user_id", userID).Delete(c.context(ctx))
	if err != nil {
		return err
	}
	if deleted == 0 {
		return sql.ErrNoRows
	}
	return nil
}
