package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/cufee/feedlr-yt/internal/metrics"
	"github.com/segmentio/ksuid"
)

const sessionLifetime = 7 * 24 * time.Hour

var (
	ErrNotFound       = errors.New("session not found")
	errInvalidSession = errors.New("session does not exist")
)

type SessionClient struct {
	db       database.SessionsClient
	recorder *metrics.Recorder
}

type Session struct {
	client *SessionClient
	data   *models.Session
	Meta   map[string]string
}

func New(db database.SessionsClient, recorder *metrics.Recorder) (*SessionClient, error) {
	return &SessionClient{db: db, recorder: recorder}, nil
}

func (c *SessionClient) recordEvent(event string, err error) {
	outcome := "success"
	if err != nil {
		outcome = "error"
	}
	c.recorder.IncUserEvent(event, outcome)
}

func (c *SessionClient) New(ctx context.Context) (Session, error) {
	id, err := ksuid.NewRandom()
	if err != nil {
		c.recordEvent("session_new", err)
		return Session{}, err
	}

	record, err := c.db.CreateSession(ctx, &models.Session{
		ID:        id.String(),
		ExpiresAt: time.Now().Add(sessionLifetime),
	})
	c.recordEvent("session_new", err)
	if err != nil {
		return Session{}, err
	}
	return Session{client: c, data: record, Meta: make(map[string]string)}, nil
}

func (c *SessionClient) Get(ctx context.Context, id string) (Session, error) {
	record, err := c.db.GetSession(ctx, id)
	c.recordEvent("session_get", err)
	if err != nil {
		return Session{}, err
	}

	meta := make(map[string]string)
	if len(record.Meta) > 0 && json.Unmarshal(record.Meta, &meta) != nil {
		// Discard partially decoded metadata without invalidating the session.
		meta = make(map[string]string)
	}
	return Session{client: c, data: record, Meta: meta}, nil
}

// GetReadOnly checks revocation and expiry without refreshing database state.
func (c *SessionClient) GetReadOnly(ctx context.Context, id string) (Session, error) {
	if id == "" {
		return Session{}, ErrNotFound
	}
	record, err := c.db.GetSessionReadOnly(ctx, id)
	if err != nil || record == nil || record.Deleted {
		return Session{}, ErrNotFound
	}
	return Session{client: c, data: record}, nil
}

func (c *SessionClient) Delete(ctx context.Context, id string) error {
	err := c.db.DeleteSession(ctx, id)
	c.recordEvent("session_delete", err)
	return err
}

func (s Session) ID() string {
	return s.data.ID
}

func (s Session) Valid() bool {
	return s.client != nil && s.client.db != nil && s.data != nil &&
		s.data.ID != "" && !s.data.ExpiresAt.Before(time.Now())
}

func (s Session) UpdateMeta(ctx context.Context, meta map[string]string) (Session, error) {
	if !s.Valid() {
		return Session{}, errInvalidSession
	}

	err := s.client.db.UpdateSessionMeta(ctx, s.data.ID, meta)
	s.client.recordEvent("session_update_meta", err)
	if err != nil {
		return Session{}, err
	}
	return s, nil
}

func (s Session) Refresh(ctx context.Context) (*http.Cookie, error) {
	if !s.Valid() {
		return nil, errInvalidSession
	}

	updated, err := s.client.db.SetSessionExpiration(ctx, s.data.ID, time.Now().Add(sessionLifetime))
	if err != nil {
		s.client.recordEvent("session_refresh", err)
		return nil, err
	}
	s.data = updated
	cookie, err := s.Cookie()
	s.client.recordEvent("session_refresh", err)
	return cookie, err
}

func (s Session) UserID() (string, bool) {
	if !s.Valid() || !s.data.UserID.Valid {
		return "", false
	}
	return s.data.UserID.String, true
}

func (s Session) Cookie() (*http.Cookie, error) {
	if !s.Valid() {
		return nil, errInvalidSession
	}
	host := os.Getenv("COOKIE_DOMAIN")
	domain, _, _ := strings.Cut(host, ":")

	return &http.Cookie{
		Name:     "session_id",
		Value:    s.data.ID,
		Expires:  s.data.ExpiresAt,
		Secure:   !strings.Contains(host, "localhost"),
		HttpOnly: true,
		Path:     "/",
		Domain:   domain,
		SameSite: http.SameSiteLaxMode,
	}, nil
}
