package auth

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/go-webauthn/webauthn/webauthn"
)

var _ webauthn.User = User{}

type userCredential struct {
	credential webauthn.Credential
	record     *models.Passkey
}

type User struct {
	ID, Username string
	credentials  []userCredential
}

func (u User) WebAuthnID() []byte {
	return []byte(u.ID)
}

func (u User) WebAuthnName() string {
	return cmp.Or(u.Username, u.ID)
}

func (u User) WebAuthnDisplayName() string {
	return u.WebAuthnName()
}

func (u User) WebAuthnCredentials() []webauthn.Credential {
	var credentials []webauthn.Credential
	for _, key := range u.credentials {
		credentials = append(credentials, key.credential)
	}
	return credentials
}

// PasskeyRecord returns the credential snapshot used for signature validation.
// Authentication persists with a compare-and-swap so another ceremony or a
// deletion cannot be overwritten by this snapshot.
func (u User) PasskeyRecord(id []byte) (*models.Passkey, bool) {
	for _, key := range u.credentials {
		if bytes.Equal(key.credential.ID, id) {
			copy := *key.record
			copy.Data = bytes.Clone(key.record.Data)
			return &copy, true
		}
	}
	return nil, false
}

func NewUser(userID, username string) (User, error) {
	if userID == "" {
		return User{}, errors.New("userID cannot be left blank")
	}
	return User{ID: userID, Username: username}, nil
}

func GetUser(ctx context.Context, db database.UsersClient, userID string) (User, error) {
	record, err := db.GetUser(ctx, userID)
	if err != nil {
		return User{}, err
	}
	return withPasskeys(ctx, db, record)
}

func FindUser(ctx context.Context, db database.UsersClient, username string) (User, error) {
	record, err := db.FindUser(ctx, username)
	if err != nil {
		return User{}, err
	}
	return withPasskeys(ctx, db, record)
}

func withPasskeys(ctx context.Context, db database.UsersClient, record *models.User) (User, error) {
	passkeys, err := db.GetUserPasskeys(ctx, record.ID)
	if err != nil && !database.IsErrNotFound(err) {
		return User{}, err
	}
	user := User{ID: record.ID, Username: record.Username}
	for _, key := range passkeys {
		var credential webauthn.Credential
		if err := json.Unmarshal(key.Data, &credential); err != nil {
			return User{}, fmt.Errorf("failed to decode credential: %w", err)
		}
		user.credentials = append(user.credentials, userCredential{credential, key})
	}
	return user, nil
}
