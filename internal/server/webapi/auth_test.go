package webapi

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/cufee/feedlr-yt/internal/logic"
	"github.com/segmentio/ksuid"
)

func sessionID(t *testing.T, res *http.Response) string {
	t.Helper()
	for _, cookie := range res.Cookies() {
		if cookie.Name == "session_id" {
			if _, err := ksuid.Parse(cookie.Value); err != nil {
				t.Fatal("session cookie does not contain the raw session ID")
			}
			if !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || cookie.Expires.IsZero() {
				t.Fatal("session cookie lost its HTTP-only, SameSite, path, or expiration attributes")
			}
			return cookie.Value
		}
	}
	t.Fatal("ceremony did not set a session cookie")
	return ""
}

func TestPasskeyRequestErrors(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		path, body, cookie string
		status             int
		code               string
	}{
		{"/auth/register/begin", `{`, "", 400, "invalid_json"},
		{"/auth/register/begin", `{"username":"tiny"}`, "", 422, "validation"},
		{"/auth/register/begin", `{"username":"<b>viewer</b>"}`, "", 422, "validation"},
		{"/auth/register/begin", `{"username":"viewer"}`, "", 409, "username_taken"},
		{"/auth/login/begin", `{"username":"view\ner"}`, "", 422, "validation"},
		{"/auth/login/begin", `{"username":"missing"}`, "", 401, "invalid_credentials"},
		{"/auth/login/begin", `{"username":"viewer"}`, f.session, 409, "already_authenticated"},
		{"/auth/login/finish", `{}`, "", 400, "invalid_credential"},
		{"/auth/register/finish", `{}`, "", 400, "invalid_credential"},
		{"/passkeys/add/begin", "", "", 401, "unauthenticated"},
		{"/passkeys/add/finish", `{}`, "", 401, "unauthenticated"},
		{"/passkeys/add/finish", `{}`, f.session, 400, "invalid_credential"},
	} {
		res, v := f.request(t, "POST", tc.path, tc.body, tc.cookie, "")
		if res.StatusCode != tc.status || v.(map[string]any)["error"].(map[string]any)["code"] != tc.code {
			t.Errorf("%s %s: got %d %#v, want %d %s", tc.path, tc.body, res.StatusCode, v, tc.status, tc.code)
		}
	}
	f.api.wa = nil
	for _, path := range []string{"/auth/login/begin", "/auth/login/finish", "/auth/register/begin", "/auth/register/finish", "/passkeys/add/begin", "/passkeys/add/finish"} {
		res, v := f.request(t, "POST", path, `{}`, f.session, "")
		if res.StatusCode != 503 || v.(map[string]any)["error"].(map[string]any)["code"] != "passkeys_unavailable" {
			t.Errorf("%s unavailable: %d %#v", path, res.StatusCode, v)
		}
	}
}

func TestRegistrationChallengeIsPurposeBoundAndRevokedOnLogout(t *testing.T) {
	f := newFixture(t)
	key := makeAssertionKey(t, "modern", false, 0)
	saveAssertionKey(t, f, key, true)
	res, v := f.request(t, "POST", "/auth/register/begin", `{"username":"newviewer"}`, "", "")
	f.check(t, v, "WebAuthnCreationOptions")
	pending := sessionID(t, res)
	challenge := v.(map[string]any)["publicKey"].(map[string]any)["challenge"].(string)
	login := key.assertion(t, assertionInput{id: key.id, handle: []byte("viewer"), challenge: challenge, origin: "http://example.com", rp: "example.com", flags: 5, count: 1})
	res, v = f.request(t, "POST", "/auth/login/finish", login, pending, "")
	if res.StatusCode != 401 || v.(map[string]any)["error"].(map[string]any)["code"] != "challenge_expired" {
		t.Fatalf("used registration challenge for login: %d %#v", res.StatusCode, v)
	}
	res, v = f.request(t, "GET", "/settings", "", pending, "")
	if res.StatusCode != 401 {
		t.Fatalf("pending account accessed settings: %d %#v", res.StatusCode, v)
	}
	res, v = f.request(t, "POST", "/logout", "", pending, "")
	if res.StatusCode != 204 {
		t.Fatalf("pending logout: %d %#v", res.StatusCode, v)
	}
	registration := makeAssertionKey(t, "new", false, 0).registration(t, challenge, "http://example.com", "example.com", 69, true)
	res, v = f.request(t, "POST", "/auth/register/finish", registration, pending, "")
	if res.StatusCode != 401 || v.(map[string]any)["error"].(map[string]any)["code"] != "challenge_expired" {
		t.Fatalf("logged-out registration: %d %#v", res.StatusCode, v)
	}
}

func TestOAuthBeginAndCallbackBindingUseNativeJSON(t *testing.T) {
	f := newFixture(t)
	t.Setenv("YOUTUBE_OAUTH_CLIENT_ID", "test-client")
	t.Setenv("YOUTUBE_OAUTH_CLIENT_SECRET", "test-secret")
	t.Setenv("YOUTUBE_OAUTH_REDIRECT_URL", "http://example.com/auth/youtube/callback")
	t.Setenv("YOUTUBE_SYNC_ENCRYPTION_SECRET", "test-only-encryption-secret")
	service, err := logic.NewYouTubeSyncService(f.db, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.api.sync = service
	res, v := f.request(t, "POST", "/settings/youtube/connect", "", f.session, "")
	if res.StatusCode != 200 {
		t.Fatalf("OAuth begin %d %#v", res.StatusCode, v)
	}
	f.check(t, v, "RedirectURL")
	var state string
	for _, cookie := range res.Cookies() {
		if cookie.Name == "youtube_sync_state" && cookie.HttpOnly {
			state = cookie.Value
		}
	}
	redirect, err := url.Parse(v.(map[string]any)["redirectUrl"].(string))
	if err != nil || redirect.Scheme != "https" || redirect.Host != "accounts.google.com" || state == "" || redirect.Query().Get("state") != state+":viewer" {
		t.Fatalf("provider URL does not bind the HTTP-only cookie to the viewer: %v (%v)", redirect, err)
	}
	for _, path := range []string{"/auth/youtube/callback", "/api/settings/youtube-sync/connect/callback"} {
		for _, tc := range []struct {
			query, cookie, session string
			status                 int
			code                   string
		}{
			{"wrong", state, f.session, 400, "invalid_oauth_state"},
			{state + ":viewer", "", f.session, 400, "invalid_oauth_state"},
			{state + ":viewer", state, f.otherSession, 400, "invalid_oauth_state"},
			{state + ":viewer", state, "", 401, "unauthenticated"},
			{state + ":viewer", state, f.session, 400, "oauth_code_missing"},
			{state + ":viewer&error=access_denied", state, f.session, 400, "oauth_cancelled"},
		} {
			req := httptest.NewRequest("GET", "http://example.com"+path+"?state="+tc.query, nil)
			if tc.cookie != "" {
				req.AddCookie(&http.Cookie{Name: "youtube_sync_state", Value: tc.cookie})
			}
			if tc.session != "" {
				req.AddCookie(&http.Cookie{Name: "session_id", Value: tc.session})
			}
			res, v := f.serve(t, req)
			if res.StatusCode != tc.status || v.(map[string]any)["error"].(map[string]any)["code"] != tc.code {
				t.Errorf("%s: got %d %#v, want %d %s", path, res.StatusCode, v, tc.status, tc.code)
			}
			if tc.session != "" {
				cookies := res.Cookies()
				if len(cookies) != 1 || cookies[0].Name != "youtube_sync_state" || cookies[0].MaxAge >= 0 {
					t.Errorf("%s %s: callback did not expire state: %v", path, tc.code, cookies)
				}
			}
		}
	}
}
