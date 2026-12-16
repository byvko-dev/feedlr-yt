package database

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"go.laravel.com/db"
)

type SessionsClient interface {
	CreateSession(ctx context.Context, data *models.Session) (*models.Session, error)
	GetSession(ctx context.Context, id string) (*models.Session, error)
	GetSessionReadOnly(ctx context.Context, id string) (*models.Session, error)
	UpdateSessionUser(ctx context.Context, id string, userID null.String, connectionID null.String) error
	UpdateSessionMeta(ctx context.Context, id string, meta map[string]string) error
	SetSessionExpiration(ctx context.Context, id string, expiresAt time.Time) (*models.Session, error)
	DeleteSession(ctx context.Context, id string) error
}

func liveSession(id string, now time.Time) *db.Query {
	return db.Table("sessions").WhereEq("id", id).WhereEq("deleted", false).WhereGt("expires_at", now)
}

func (c *postgresClient) GetSession(ctx context.Context, id string) (*models.Session, error) {
	now := time.Now()
	return oneRecord(liveSession(id, now).UpdateReturning[models.Session](c.context(ctx), db.Values{"last_used": now}))
}

// GetSessionReadOnly authenticates frequent media requests without a write to
// last_used or the login expiration on each range request.
func (c *postgresClient) GetSessionReadOnly(ctx context.Context, id string) (*models.Session, error) {
	return oneRecord(liveSession(id, time.Now()).First[models.Session](c.context(ctx)))
}

func (c *postgresClient) CreateSession(ctx context.Context, session *models.Session) (*models.Session, error) {
	now := time.Now()
	if session.ExpiresAt.Before(now) {
		return nil, errors.New("invalid expiration time")
	}
	return insertSession(c.context(ctx), session, now)
}

func insertSession(ctx context.Context, session *models.Session, now time.Time) (*models.Session, error) {
	session.ID = ensureID(session.ID)
	session.CreatedAt = cmp.Or(session.CreatedAt, now)
	session.UpdatedAt = cmp.Or(session.UpdatedAt, now)
	session.LastUsed = now
	if session.Meta == nil {
		session.Meta = []byte{}
	}
	err := db.Table("sessions").Insert(ctx, db.Values{
		"id": session.ID, "created_at": session.CreatedAt, "updated_at": session.UpdatedAt,
		"user_id": session.UserID, "connection_id": session.ConnectionID, "expires_at": session.ExpiresAt,
		"last_used": session.LastUsed, "deleted": session.Deleted, "meta": session.Meta,
	})
	if err != nil {
		return nil, err
	}
	return session, nil
}

func (c *postgresClient) updateLiveSession(ctx context.Context, id string, values db.Values) error {
	now := time.Now()
	values["last_used"] = now
	updated, err := liveSession(id, now).Update(c.context(ctx), values)
	if err != nil {
		return err
	}
	if updated == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (c *postgresClient) UpdateSessionUser(ctx context.Context, id string, userID null.String, connectionID null.String) error {
	return c.updateLiveSession(ctx, id, db.Values{"user_id": userID, "connection_id": connectionID})
}

func (c *postgresClient) UpdateSessionMeta(ctx context.Context, id string, meta map[string]string) error {
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	return c.updateLiveSession(ctx, id, db.Values{"meta": data})
}

func (c *postgresClient) SetSessionExpiration(ctx context.Context, id string, expiresAt time.Time) (*models.Session, error) {
	var session *models.Session
	err := c.immediate(ctx, "session:"+id, func(conn *stateConn) error {
		now := time.Now()
		// Return the current security fields without writing back a stale challenge or revocation.
		var err error
		session, err = oneRecord(liveSession(id, now).On(conn).UpdateReturning[models.Session](ctx, db.Values{
			"expires_at": expiresAt, "last_used": now,
		}))
		return err
	})
	return session, err
}

func (c *postgresClient) DeleteSession(ctx context.Context, id string) error {
	return c.updateLiveSession(ctx, id, db.Values{"deleted": true})
}
