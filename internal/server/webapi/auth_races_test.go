package webapi

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/cufee/feedlr-yt/internal/database"
	"github.com/cufee/feedlr-yt/internal/database/models"
	"github.com/go-webauthn/webauthn/webauthn"
)

type pausedAuthCommit struct {
	database.Client
	beforeCommit func()
	once         sync.Once
}

func (d *pausedAuthCommit) AuthenticateSession(ctx context.Context, p database.AuthenticationProof) (*models.Session, error) {
	d.once.Do(d.beforeCommit)
	return d.Client.AuthenticateSession(ctx, p)
}
func (d *pausedAuthCommit) CreateUserWithPasskeySession(ctx context.Context, id, name string, data []byte, source, claim string) (*models.Session, error) {
	d.once.Do(d.beforeCommit)
	return d.Client.CreateUserWithPasskeySession(ctx, id, name, data, source, claim)
}
func (d *pausedAuthCommit) AddUserPasskeyForClaim(ctx context.Context, user string, data []byte, source, claim string) error {
	d.once.Do(d.beforeCommit)
	return d.Client.AddUserPasskeyForClaim(ctx, user, data, source, claim)
}

func TestAuthenticationCommitRejectsNewerConsumedCeremonyAndDeletedCredential(t *testing.T) {
	for _, scenario := range []string{"newer consumed challenge", "deleted credential", "logout"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFixture(t)
			key := makeAssertionKey(t, "modern", false, 0)
			saveAssertionKey(t, f, key, true)
			saveAssertionKey(t, f, makeAssertionKey(t, "spare", false, 0), true)
			challenge, cookie, _ := beginAssertion(t, f, `{}`, "")
			beforeLogin := func() {
				switch scenario {
				case "newer consumed challenge":
					newer, next, _ := beginAssertion(t, f, `{}`, cookie)
					if next != cookie {
						t.Fatal("pending namespace changed")
					}
					invalid := key.assertion(t, assertionInput{id: key.id, handle: []byte("viewer"), challenge: newer, origin: "http://example.com", rp: "example.com", flags: 5, count: 2, badSignature: true})
					response, value := f.request(t, "POST", "/auth/login/finish", invalid, cookie, "")
					if response.StatusCode != 401 {
						t.Fatalf("newer invalid assertion: %d %#v", response.StatusCode, value)
					}
				case "deleted credential":
					keys, err := f.db.GetUserPasskeys(context.Background(), "viewer")
					if err != nil {
						t.Fatal(err)
					}
					for _, stored := range keys {
						var credential webauthn.Credential
						if err := json.Unmarshal(stored.Data, &credential); err != nil {
							t.Fatal(err)
						}
						if string(credential.ID) == "modern" {
							if err := f.db.DeleteUserPasskeyKeepingOne(context.Background(), "viewer", stored.ID); err != nil {
								t.Fatal(err)
							}
						}
					}
				case "logout":
					response, value := f.request(t, "POST", "/logout", "", cookie, "")
					if response.StatusCode != 204 {
						t.Fatalf("logout: %d %#v", response.StatusCode, value)
					}
				}
			}
			f.api.db = &pausedAuthCommit{Client: f.db, beforeCommit: beforeLogin}
			body := key.assertion(t, assertionInput{id: key.id, handle: []byte("viewer"), challenge: challenge, origin: "http://example.com", rp: "example.com", flags: 5, count: 1})
			response, value := f.request(t, "POST", "/auth/login/finish", body, cookie, "")
			if response.StatusCode != 401 {
				t.Fatalf("older verification authorized a session: %d %#v", response.StatusCode, value)
			}
		})
	}
}

func TestSupersededEnrollmentDoesNotCreateAccountOrAdditionalKey(t *testing.T) {
	for _, additional := range []bool{false, true} {
		t.Run(map[bool]string{false: "signup", true: "additional key"}[additional], func(t *testing.T) {
			f := newFixture(t)
			key := makeAssertionKey(t, "enrollment", false, 0)
			path, body, cookie := "/auth/register", `{"username":"enrollment"}`, ""
			if additional {
				path, body, cookie = "/passkeys/add", "", f.session
				saveAssertionKey(t, f, makeAssertionKey(t, "existing", false, 0), true)
			}
			response, value := f.request(t, "POST", path+"/begin", body, cookie, "")
			if response.StatusCode != 200 {
				t.Fatalf("begin: %d %#v", response.StatusCode, value)
			}
			f.check(t, value, "WebAuthnCreationOptions")
			if !additional {
				cookie = sessionID(t, response)
			}
			challenge := value.(map[string]any)["publicKey"].(map[string]any)["challenge"].(string)
			newerConsumed := func() {
				response, value := f.request(t, "POST", path+"/begin", body, cookie, "")
				if response.StatusCode != 200 {
					t.Fatalf("newer begin: %d %#v", response.StatusCode, value)
				}
				newer := value.(map[string]any)["publicKey"].(map[string]any)["challenge"].(string)
				response, value = f.request(t, "POST", path+"/finish", key.registration(t, newer, "http://example.com", "example.com", 65, true), cookie, "")
				if response.StatusCode != 401 {
					t.Fatalf("newer unverified creation: %d %#v", response.StatusCode, value)
				}
			}
			f.api.db = &pausedAuthCommit{Client: f.db, beforeCommit: newerConsumed}
			response, value = f.request(t, "POST", path+"/finish", key.registration(t, challenge, "http://example.com", "example.com", 69, true), cookie, "")
			if response.StatusCode != 401 {
				t.Fatalf("superseded enrollment succeeded: %d %#v", response.StatusCode, value)
			}
			if additional {
				keys, err := f.db.GetUserPasskeys(context.Background(), "viewer")
				if err != nil || len(keys) != 1 {
					t.Fatalf("stale finish added credential: %v %v", keys, err)
				}
			} else if _, err := f.db.FindUser(context.Background(), "enrollment"); !database.IsErrNotFound(err) {
				t.Fatalf("stale finish reserved account: %v", err)
			}
		})
	}
}
