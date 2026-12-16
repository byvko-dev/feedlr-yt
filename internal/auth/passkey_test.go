package auth

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/dbtest"
	"github.com/cufee/feedlr-yt/internal/database/models"
)

func TestLegacyPasskeyLoginUpdatesPersist(t *testing.T) {
	db, err := database.NewPostgresClient(dbtest.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()
	if _, err := db.CreateUser(ctx, "test-user", "test-user"); err != nil {
		t.Fatal(err)
	}
	// The old library stored the attestation format in attestationType.
	legacy := []byte(`{"id":"AQID","publicKey":"BAUG","attestationType":"packed","flags":{"userPresent":true,"userVerified":true,"backupEligible":true,"backupState":false},"authenticator":{"signCount":1}}`)
	key := &models.Passkey{UserID: "test-user", Label: "existing key", Data: legacy}
	if err := db.SaveUserPasskey(ctx, key); err != nil {
		t.Fatal(err)
	}
	user, err := GetUser(ctx, db, "test-user")
	if err != nil {
		t.Fatal(err)
	}
	credential := user.WebAuthnCredentials()[0]
	if credential.AttestationFormat != "packed" || credential.AttestationType != "" {
		t.Fatalf("legacy attestation was not migrated: %+v", credential)
	}
	record, ok := user.PasskeyRecord(credential.ID)
	if !ok {
		t.Fatal("missing legacy credential snapshot")
	}
	credential.Authenticator.SignCount = 2
	credential.Flags.BackupState = true
	updated, err := json.Marshal(credential)
	if err != nil {
		t.Fatal(err)
	}
	challenge := map[string]string{"type": "webauthn-login", "data": "legacy"}
	meta, err := json.Marshal(challenge)
	if err != nil {
		t.Fatal(err)
	}
	s, err := db.CreateSession(ctx, &models.Session{Meta: meta, ExpiresAt: time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := db.ConsumeSessionChallenge(ctx, s.ID, challenge); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	proof := database.AuthenticationProof{
		SourceID: s.ID, UserID: user.ID, Claim: database.SessionChallengeClaim(challenge),
		PasskeyID: record.ID, ExpectedCredential: record.Data, UpdatedCredential: updated,
	}
	if _, err := db.AuthenticateSession(ctx, proof); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AuthenticateSession(ctx, proof); !database.IsErrNotFound(err) {
		t.Fatalf("replayed session claim: %v", err)
	}
	keys, err := db.GetUserPasskeys(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 || keys[0].ID != key.ID || keys[0].Label != key.Label {
		t.Fatalf("credential update replaced or duplicated the existing key: %+v", keys)
	}
	if err := json.Unmarshal(keys[0].Data, &credential); err != nil {
		t.Fatal(err)
	}
	if credential.Authenticator.SignCount != 2 || !credential.Flags.BackupState || credential.AttestationFormat != "packed" {
		t.Fatalf("credential state was not persisted: %+v", credential)
	}
}
