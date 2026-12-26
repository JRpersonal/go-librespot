package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/devgianlu/go-librespot/login5"
	"github.com/devgianlu/go-librespot/session"
)

// POST /token/account mints an access token for ANOTHER account than the one
// the session is logged in as, from that account's stored credential.
//
// A controller that keeps the logins of several household accounts (SoundTouch
// Reborn switches the daemon between them per preset key) needs to know, before
// it switches, whether the other account is playing on one of its own devices
// right now: switching to it and starting playback would take the account's
// single stream away from that person's phone. The Web API answers that
// (GET /v1/me/player), but only with that account's token, and the daemon could
// only hand out the session's own.
//
// The token comes from a Login5 of its own (login5.Login5.Fork) with the
// session's device id and client token. Nothing of the session changes, no
// access point connection is opened for the other account, no Connect device is
// registered under it and nothing is persisted, so the account's devices see
// nothing of the request.

// accountTokenTimeout bounds one mint. Login5 retries a transient failure until
// its context ends, and the caller is waiting on a key press.
const accountTokenTimeout = 15 * time.Second

// accountTokenMint mints a token for username from its stored credential.
type accountTokenMint func(ctx context.Context, username string, data []byte) (string, error)

// accountTokenMinterOverride replaces the session's minter in tests.
var accountTokenMinterOverride accountTokenMint

// accountTokenMinter is the minter this player uses: its session's, captured
// on the loop so the detached work does not read the player.
func (p *AppPlayer) accountTokenMinter() accountTokenMint {
	if accountTokenMinterOverride != nil {
		return accountTokenMinterOverride
	}
	sess := p.sess
	return sess.AccessTokenFor
}

// tokenForAccountReply turns a mint's outcome into the API answer. A credential
// Spotify refuses, or one that logs in as another account, is a 403: the
// caller's stored login is no good, and retrying will not change that.
func tokenForAccountReply(token string, err error) (any, error) {
	if err == nil {
		if token == "" {
			return nil, fmt.Errorf("failed minting account token: empty token")
		}
		return &ApiToken{Token: token}, nil
	}
	var loginErr *login5.LoginError
	if errors.As(err, &loginErr) || errors.Is(err, session.ErrCredentialAccountMismatch) {
		return nil, fmt.Errorf("%w: %w", ErrForbidden, err)
	}
	return nil, fmt.Errorf("failed minting account token: %w", err)
}
