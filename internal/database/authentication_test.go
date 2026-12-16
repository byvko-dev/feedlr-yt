package database

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/aarondl/null/v9"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/matryer/is"
)

func TestSessionChallengeCanBeConsumedOnlyOnceAcrossConnections(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := newTestClients(t, 2)
	meta := map[string]string{"type": "webauthn-login", "data": "challenge"}
	encoded, err := json.Marshal(meta)
	is.NoErr(err)
	s, err := clients[0].CreateSession(ctx, &models.Session{ExpiresAt: time.Now().Add(time.Hour), Meta: encoded})
	is.NoErr(err)
	reject := wantResult(t, false)
	reject(clients[1].ConsumeSessionChallenge(ctx, s.ID, map[string]string{"type": "webauthn-login", "data": "old"}))
	wins := concurrently(t, 2, func(i int) (bool, error) {
		return clients[i].ConsumeSessionChallenge(ctx, s.ID, meta)
	})
	is.True(wins[0] != wins[1])
	for _, deleted := range []bool{false, true} {
		expiry := time.Now().Add(-time.Hour)
		if deleted {
			expiry = time.Now().Add(time.Hour)
		}
		_, err := clients[0].conn.Exec(ctx, "UPDATE sessions SET meta=?,expires_at=?,deleted=? WHERE id=?", encoded, expiry, deleted, s.ID)
		is.NoErr(err)
		reject(clients[1].ConsumeSessionChallenge(ctx, s.ID, meta))
	}
}

func claimedSession(t *testing.T, c *postgresClient, userID null.String, kind string) (string, string) {
	t.Helper()
	is, ctx := is.New(t), t.Context()
	meta := map[string]string{"type": kind, "data": "challenge-A"}
	encoded, err := json.Marshal(meta)
	is.NoErr(err)
	s, err := c.CreateSession(ctx, &models.Session{UserID: userID, ExpiresAt: time.Now().Add(time.Hour), Meta: encoded})
	is.NoErr(err)
	wantResult(t, true)(c.ConsumeSessionChallenge(ctx, s.ID, meta))
	return s.ID, SessionChallengeClaim(meta)
}

func registerWithPasskey(t *testing.T, c *postgresClient, id, name string, data []byte) error {
	t.Helper()
	source, claim := claimedSession(t, c, null.String{}, "webauthn-register")
	_, err := c.CreateUserWithPasskeySession(t.Context(), id, name, data, source, claim)
	return err
}

func TestRegistrationRollsBackAccountWhenCredentialCannotBeStored(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := newTestClients(t, 2)
	c, peer := clients[0], clients[1]
	_, err := c.conn.Exec(ctx, `ALTER TABLE passkeys ADD CONSTRAINT reject_initial_key CHECK (false)`)
	is.NoErr(err)
	key := []byte(`{"id":"a2V5"}`)
	err = registerWithPasskey(t, c, "failed", "new-user", key)
	requireConstraint(t, err, "reject_initial_key")
	_, err = peer.GetUser(ctx, "failed")
	is.True(IsErrNotFound(err))
	_, err = c.conn.Exec(ctx, "ALTER TABLE passkeys DROP CONSTRAINT reject_initial_key")
	is.NoErr(err)
	is.NoErr(registerWithPasskey(t, peer, "good", "new-user", key))
	err = registerWithPasskey(t, c, "duplicate", "NEW-USER", []byte(`{"id":"b3RoZXI="}`))
	is.True(errors.Is(err, ErrUsernameNotAvailable))
}

func TestCredentialIDsAreGloballyUniqueAcrossConcurrentRegistrations(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := newTestClients(t, 2)
	users := []string{"alice", "bob"}
	data := [][]byte{[]byte(`{"id":"Z2xvYmFs"}`), []byte(`{"id":"Z2xvYmFs","authenticator":{"signCount":1}}`)}
	var sources, claims [2]string
	for i, c := range clients {
		sources[i], claims[i] = claimedSession(t, c, null.String{}, "webauthn-register")
	}
	wins := concurrently(t, 2, func(i int) (bool, error) {
		_, err := clients[i].CreateUserWithPasskeySession(ctx, users[i], users[i], data[i], sources[i], claims[i])
		if errors.Is(err, ErrCredentialAlreadyRegistered) {
			return false, nil
		}
		return true, err
	})
	is.True(wins[0] != wins[1])
	loser := users[slices.Index(wins, false)]
	_, err := clients[0].CreateUser(ctx, loser, loser) // losing registration didn't reserve its username
	is.NoErr(err)
	source, claim := claimedSession(t, clients[0], null.StringFrom(loser), "webauthn-add")
	err = clients[1].AddUserPasskeyForClaim(ctx, loser, data[0], source, claim)
	is.True(errors.Is(err, ErrCredentialAlreadyRegistered))
}

func viewerPasskeys(t *testing.T, c *postgresClient, count int) []*models.Passkey {
	t.Helper()
	keys, err := c.GetUserPasskeys(t.Context(), "viewer")
	if err != nil || len(keys) != count {
		t.Fatalf("viewer has %d keys, want %d: %v", len(keys), count, err)
	}
	return keys
}

func enrollSecondKey(t *testing.T, c *postgresClient) {
	t.Helper()
	source, claim := claimedSession(t, c, null.StringFrom("viewer"), "webauthn-add")
	is.New(t).NoErr(c.AddUserPasskeyForClaim(t.Context(), "viewer", []byte(`{"id":"b3RoZXI="}`), source, claim))
}

func TestPasskeyUpdatesPreserveLabelsAndCannotResurrectDeletedKeys(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := newTestClients(t, 2)
	c, peer := clients[0], clients[1]
	is.NoErr(registerWithPasskey(t, c, "viewer", "viewer", []byte(`{"id":"a2V5"}`)))
	key := viewerPasskeys(t, c, 1)[0]
	proof := AuthenticationProof{UserID: "viewer", PasskeyID: key.ID, ExpectedCredential: key.Data,
		UpdatedCredential: []byte(`{"id":"a2V5","authenticator":{"signCount":1}}`)}
	login := func() error {
		proof.SourceID, proof.Claim = claimedSession(t, c, null.String{}, "webauthn-login")
		_, err := c.AuthenticateSession(ctx, proof)
		return err
	}
	key.Label = "My phone"
	is.NoErr(peer.SaveUserPasskey(ctx, key))
	is.NoErr(login())
	updated := viewerPasskeys(t, peer, 1)[0]
	is.Equal(updated.Label, key.Label)
	is.Equal(updated.Data, proof.UpdatedCredential)
	is.True(errors.Is(login(), ErrCredentialChanged))
	enrollSecondKey(t, peer)
	is.NoErr(peer.DeleteUserPasskeyKeepingOne(ctx, "viewer", key.ID))
	proof.ExpectedCredential = updated.Data
	is.True(errors.Is(login(), ErrCredentialChanged))
	is.True(viewerPasskeys(t, peer, 1)[0].ID != key.ID)
}

func TestConcurrentPasskeyRemovalAlwaysLeavesOneCredential(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := newTestClients(t, 2)
	is.NoErr(registerWithPasskey(t, clients[0], "viewer", "viewer", []byte(`{"id":"a2V5"}`)))
	enrollSecondKey(t, clients[0])
	keys := viewerPasskeys(t, clients[0], 2)
	wins := concurrently(t, 2, func(i int) (bool, error) {
		err := clients[i].DeleteUserPasskeyKeepingOne(ctx, "viewer", keys[i].ID)
		if errors.Is(err, ErrLastPasskey) {
			return false, nil
		}
		return true, err
	})
	is.True(wins[0] != wins[1])
	is.Equal(viewerPasskeys(t, clients[0], 1)[0].ID, keys[slices.Index(wins, false)].ID)
}

func supersedeClaim(t *testing.T, c *postgresClient, id, kind string) {
	t.Helper()
	newer := map[string]string{"type": kind, "data": "challenge-B"}
	is.New(t).NoErr(c.UpdateSessionMeta(t.Context(), id, newer))
	wantResult(t, true)(c.ConsumeSessionChallenge(t.Context(), id, newer))
}

func TestAuthenticationRotatesOnceAndCannotUndoLogoutOrNewChallenge(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := newTestClients(t, 2)
	c, peer := clients[0], clients[1]
	is.NoErr(registerWithPasskey(t, c, "viewer", "viewer", []byte(`{"id":"a2V5"}`)))
	key := viewerPasskeys(t, c, 1)[0]
	proof := AuthenticationProof{UserID: "viewer", PasskeyID: key.ID, ExpectedCredential: key.Data, UpdatedCredential: key.Data}
	proof.SourceID, proof.Claim = claimedSession(t, c, null.String{}, "webauthn-login")
	is.NoErr(c.DeleteSession(ctx, proof.SourceID))
	_, err := peer.AuthenticateSession(ctx, proof)
	is.True(IsErrNotFound(err))
	proof.SourceID, proof.Claim = claimedSession(t, c, null.String{}, "webauthn-login")
	supersedeClaim(t, c, proof.SourceID, "webauthn-login")
	_, err = peer.AuthenticateSession(ctx, proof)
	is.True(IsErrNotFound(err))

	proof.SourceID, proof.Claim = claimedSession(t, c, null.String{}, "webauthn-login")
	results := concurrently(t, 2, func(i int) (*models.Session, error) {
		s, err := clients[i].AuthenticateSession(ctx, proof)
		if IsErrNotFound(err) {
			return nil, nil
		}
		if err == nil && s == nil {
			return nil, errors.New("rotation neither issued a session nor rejected the claim")
		}
		return s, err
	})
	winners := slices.DeleteFunc(results, func(s *models.Session) bool { return s == nil })
	is.Equal(len(winners), 1)
	is.Equal(winners[0].UserID, null.StringFrom("viewer"))
	stored, err := peer.GetSession(ctx, winners[0].ID)
	is.NoErr(err)
	is.Equal(stored.UserID, null.StringFrom("viewer"))
	_, err = c.GetSessionReadOnly(ctx, proof.SourceID)
	is.True(IsErrNotFound(err))
}

func TestSupersededRegistrationAndAdditionalKeyHaveNoCommittedSideEffects(t *testing.T) {
	is, ctx := is.New(t), t.Context()
	clients := newTestClients(t, 2)
	c, peer := clients[0], clients[1]
	is.NoErr(registerWithPasskey(t, c, "viewer", "viewer", []byte(`{"id":"a2V5"}`)))
	key := []byte(`{"id":"c3RhbGU="}`)
	source, claim := claimedSession(t, c, null.String{}, "webauthn-register")
	supersedeClaim(t, c, source, "webauthn-register")
	_, err := peer.CreateUserWithPasskeySession(ctx, "stale", "stale-account", key, source, claim)
	is.True(IsErrNotFound(err))
	_, err = c.GetUser(ctx, "stale")
	is.True(IsErrNotFound(err))

	_, err = c.CreateUser(ctx, "other", "other")
	is.NoErr(err)
	source, claim = claimedSession(t, c, null.StringFrom("viewer"), "webauthn-add")
	is.True(IsErrNotFound(peer.AddUserPasskeyForClaim(ctx, "other", key, source, claim)))
	supersedeClaim(t, c, source, "webauthn-add")
	is.True(IsErrNotFound(peer.AddUserPasskeyForClaim(ctx, "viewer", key, source, claim)))
	viewerPasskeys(t, c, 1)
}
