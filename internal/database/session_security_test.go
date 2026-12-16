package database

import (
	"context"
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/matryer/is"
)

func TestSessionRefreshCannotRestoreConsumedChallengeOrRevokedSession(t *testing.T) {
	clients := newTestClients(t, 2)
	_, err := clients[0].CreateUser(t.Context(), "viewer", "viewer")
	is.New(t).NoErr(err)
	for _, id := range []string{"consumed", "revoked"} {
		t.Run(id, func(t *testing.T) {
			is := is.New(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			_, err := clients[0].CreateSession(ctx, &models.Session{
				ID: id, ExpiresAt: time.Now().Add(time.Hour), UserID: null.StringFrom("viewer"),
				Meta: []byte(`{"type":"webauthn-add","data":"challenge"}`),
			})
			is.NoErr(err)
			tx, err := clients[0].conn.Pool().BeginTx(ctx, nil)
			is.NoErr(err)
			defer tx.Rollback()
			deleted := id == "revoked"
			consumed := claimedSessionMeta("claimed")
			_, err = tx.ExecContext(ctx, "UPDATE sessions SET meta=$1,deleted=$2 WHERE id=$3", consumed, deleted, id)
			is.NoErr(err)

			expires := time.Now().Add(7 * 24 * time.Hour).Truncate(time.Microsecond)
			var refreshed *models.Session
			done := make(chan error, 1)
			go func() {
				var err error
				refreshed, err = clients[1].SetSessionExpiration(ctx, id, expires)
				done <- err
			}()
			waitForBlockedQuery(t, clients[0])
			is.NoErr(tx.Commit())
			err = <-done
			stored, readErr := clients[0].GetSessionReadOnly(ctx, id)
			if deleted {
				is.True(IsErrNotFound(err) && IsErrNotFound(readErr))
				return
			}
			is.NoErr(err)
			is.NoErr(readErr)
			for _, s := range []*models.Session{refreshed, stored} {
				is.Equal(s.Meta, consumed)
				is.Equal(s.UserID.String, "viewer")
				is.True(s.ExpiresAt.Equal(expires))
			}
		})
	}
}
