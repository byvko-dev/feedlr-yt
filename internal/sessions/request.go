package sessions

// A pending WebAuthn ceremony has a session but no authenticated identifier.
// Feedlr only accepts passkeys, never passwords or remember-me tokens.
type Viewer struct {
	ID      string
	Session Session
}

func (v Viewer) AuthIdentifier() string  { return v.ID }
func (Viewer) AuthPassword() string      { return "" }
func (Viewer) AuthRememberToken() string { return "" }
