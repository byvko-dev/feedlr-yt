package database

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/segmentio/ksuid"
	"go.laravel.com/db"
)

var ErrCredentialAlreadyRegistered = errors.New("credential already registered")
var ErrLastPasskey = errors.New("at least one passkey must remain")
var ErrCredentialChanged = errors.New("credential changed during verification")

// Credential and username uniqueness span every account, so account and
// passkey changes serialize on one lock.
const authLock = "auth"

// Claim identity survives consumption without retaining a reusable challenge.
// Distinct ceremonies cannot become indistinguishable when both are consumed.
func SessionChallengeClaim(expected map[string]string) string {
	encoded, _ := json.Marshal(expected)
	hash := sha256.Sum256(encoded)
	return hex.EncodeToString(hash[:])
}

func claimedSessionMeta(claim string) []byte {
	encoded, _ := json.Marshal(map[string]string{"type": "webauthn-claimed", "claim": claim})
	return encoded
}

func requireSessionClaim(ctx context.Context, sourceID, claim string, userID *string) error {
	query := liveSession(sourceID, time.Now()).WhereEq("meta", claimedSessionMeta(claim))
	if userID == nil {
		query = query.WhereNull("user_id")
	} else {
		query = query.WhereEq("user_id", *userID)
	}
	// Hold the claim through enrollment, which does not rotate the signed-in session.
	owned, err := query.LockForUpdate().Exists(ctx)
	if err != nil {
		return err
	}
	if !owned {
		return sql.ErrNoRows
	}
	return nil
}

func credentialID(data []byte) ([]byte, error) {
	var credential struct {
		ID []byte `json:"id"`
	}
	if err := json.Unmarshal(data, &credential); err != nil {
		return nil, err
	}
	if len(credential.ID) == 0 || len(credential.ID) > 1023 {
		return nil, errors.New("invalid credential ID")
	}
	return credential.ID, nil
}

func ensureUniqueCredential(ctx context.Context, data []byte) error {
	id, err := credentialID(data)
	if err != nil {
		return err
	}
	for stored, err := range db.Table("passkeys").Select("data").Cursor[[]byte](ctx) {
		if err != nil {
			return err
		}
		other, err := credentialID(stored)
		if err != nil {
			return err
		}
		if bytes.Equal(id, other) {
			return ErrCredentialAlreadyRegistered
		}
	}
	return nil
}

// ConsumeSessionChallenge claims a ceremony once, including when finish
// requests arrive simultaneously. A failed verification requires a new begin.
func (c *postgresClient) ConsumeSessionChallenge(ctx context.Context, id string, expected map[string]string) (bool, error) {
	encoded, err := json.Marshal(expected)
	if err != nil {
		return false, err
	}
	claimed := false
	err = c.immediate(ctx, "session:"+id, func(conn *stateConn) error {
		count, err := liveSession(id, time.Now()).On(conn).WhereEq("meta", encoded).Update(ctx, db.Values{
			"meta": claimedSessionMeta(SessionChallengeClaim(expected)),
		})
		claimed = count == 1
		return err
	})
	return claimed, err
}

// Account and initial credential are one commit; a storage failure must not
// reserve a username for an account that cannot authenticate.
func (c *postgresClient) CreateUserWithPasskey(ctx context.Context, id, username string, credential []byte) error {
	return c.immediate(ctx, authLock, func(conn *stateConn) error {
		return createUserWithPasskey(conn.Context(ctx), id, username, credential)
	})
}

func createUserWithPasskey(ctx context.Context, id, username string, credential []byte) error {
	if err := ensureUniqueCredential(ctx, credential); err != nil {
		return err
	}
	taken, err := db.Table("users").WhereRaw("lower(username) = lower(?)", username).Exists(ctx)
	if err != nil {
		return err
	}
	if taken {
		return ErrUsernameNotAvailable
	}
	user, err := insertUser(ctx, id, username)
	if err != nil {
		return err
	}
	return insertPasskey(ctx, &models.Passkey{UserID: user.ID, Data: credential})
}

func (c *postgresClient) CreateUserWithPasskeySession(ctx context.Context, id, username string, data []byte, sourceID, claim string) (*models.Session, error) {
	var session *models.Session
	err := c.immediate(ctx, authLock, func(conn *stateConn) error {
		ctx := conn.Context(ctx)
		if err := requireSessionClaim(ctx, sourceID, claim, nil); err != nil {
			return err
		}
		id := ensureID(id)
		if err := createUserWithPasskey(ctx, id, username, data); err != nil {
			return err
		}
		var err error
		session, err = rotateConsumedSession(ctx, sourceID, id, claim)
		return err
	})
	return session, err
}

// AddUserPasskey enforces credential-ID uniqueness across every account in the
// same transaction as insertion. No identifying attestation is required.
func (c *postgresClient) AddUserPasskey(ctx context.Context, userID string, data []byte) error {
	return c.immediate(ctx, authLock, func(conn *stateConn) error {
		return addUserPasskey(conn.Context(ctx), userID, data)
	})
}

func (c *postgresClient) AddUserPasskeyForClaim(ctx context.Context, userID string, data []byte, sourceID, claim string) error {
	return c.immediate(ctx, authLock, func(conn *stateConn) error {
		ctx := conn.Context(ctx)
		if err := requireSessionClaim(ctx, sourceID, claim, &userID); err != nil {
			return err
		}
		return addUserPasskey(ctx, userID, data)
	})
}

func requireUser(ctx context.Context, userID string) error {
	exists, err := db.Table("users").WhereEq("id", userID).Exists(ctx)
	if err != nil {
		return err
	}
	if !exists {
		return sql.ErrNoRows
	}
	return nil
}

func addUserPasskey(ctx context.Context, userID string, data []byte) error {
	if err := requireUser(ctx, userID); err != nil {
		return err
	}
	if err := ensureUniqueCredential(ctx, data); err != nil {
		return err
	}
	return insertPasskey(ctx, &models.Passkey{UserID: userID, Data: data})
}

func (c *postgresClient) DeleteUserPasskeyKeepingOne(ctx context.Context, userID, id string) error {
	return c.immediate(ctx, authLock, func(conn *stateConn) error {
		keys := db.Table("passkeys").On(conn).WhereEq("user_id", userID)
		key := keys.WhereEq("id", id)
		owned, err := key.Exists(ctx)
		if err != nil {
			return err
		}
		if !owned {
			return sql.ErrNoRows
		}
		count, err := keys.Count(ctx)
		if err != nil {
			return err
		}
		if count <= 1 {
			return ErrLastPasskey
		}
		_, err = key.Delete(ctx)
		return err
	})
}

type AuthenticationProof struct {
	SourceID, UserID, Claim, PasskeyID    string
	ExpectedCredential, UpdatedCredential []byte
}

// Signature validation produces a key snapshot. Persist it and rotate the exact
// consumed ceremony in one commit, losing to deletion, logout or a newer begin.
func (c *postgresClient) AuthenticateSession(ctx context.Context, proof AuthenticationProof) (*models.Session, error) {
	var session *models.Session
	err := c.immediate(ctx, authLock, func(conn *stateConn) error {
		ctx := conn.Context(ctx)
		if err := requireSessionClaim(ctx, proof.SourceID, proof.Claim, nil); err != nil {
			return err
		}
		if err := requireUser(ctx, proof.UserID); err != nil {
			return err
		}
		count, err := db.Table("passkeys").WhereEq("id", proof.PasskeyID).WhereEq("user_id", proof.UserID).
			WhereEq("data", proof.ExpectedCredential).Update(ctx, db.Values{"data": proof.UpdatedCredential, "updated_at": time.Now()})
		if err != nil {
			return err
		}
		if count != 1 {
			return ErrCredentialChanged
		}
		session, err = rotateConsumedSession(ctx, proof.SourceID, proof.UserID, proof.Claim)
		return err
	})
	return session, err
}

func rotateConsumedSession(ctx context.Context, sourceID, userID, claim string) (*models.Session, error) {
	id, err := ksuid.NewRandom()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	count, err := liveSession(sourceID, now).WhereNull("user_id").WhereEq("meta", claimedSessionMeta(claim)).
		Update(ctx, db.Values{"deleted": true})
	if err != nil {
		return nil, err
	}
	if count != 1 {
		return nil, sql.ErrNoRows
	}
	session := &models.Session{ID: id.String(), UserID: null.StringFrom(userID), ExpiresAt: now.Add(7 * 24 * time.Hour), Meta: []byte(`{}`)}
	return insertSession(ctx, session, now)
}
