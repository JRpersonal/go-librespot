package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"

	librespot "github.com/devgianlu/go-librespot"
	"github.com/devgianlu/go-librespot/ap"
	"github.com/devgianlu/go-librespot/login5"
	"github.com/devgianlu/go-librespot/session"
)

// POST /account/switch logs the running daemon in as another account from its
// stored credential.
//
// A controller that keeps the logins of several household accounts (SoundTouch
// Reborn switches between them per preset key) could so far only write the
// credential into the state file and restart the process. On a speaker that
// takes about five seconds, most of them for things a running daemon already
// has: the process itself, the endpoint directory, open connections.
//
// The new account is logged in BEFORE the old session is torn down, so a
// refused or failed login leaves everything as it was.

// switchAccount logs in with the stored credential in data and installs the
// new player with setSession.
func (app *App) switchAccount(ctx context.Context, data ApiSwitchAccount, setSession func(*AppPlayer)) (err error) {
	app.loginMu.Lock()
	defer app.loginMu.Unlock()

	app.stateMu.Lock()
	app.switching = true
	app.stateMu.Unlock()
	defer func() {
		app.stateMu.Lock()
		app.switching = false
		held := app.saveDirty
		app.stateMu.Unlock()

		// Not after a failure: the client restarts the daemon on the
		// credentials it has put into the state file.
		if err == nil && held {
			app.requestPersist()
		}
	}()

	start := time.Now()
	next, err := app.newAppPlayer(ctx, session.StoredCredentials{Username: data.Username, Data: data.Data})
	if err != nil {
		return switchAccountError(err)
	}
	if next.sess.Username() != data.Username {
		next.Close()
		return switchAccountError(session.ErrCredentialAccountMismatch)
	}
	// Run would do this, after the old session is gone.
	if err := next.sess.Dealer().Connect(next.ctx); err != nil {
		next.Close()
		return switchAccountError(fmt.Errorf("failed connecting to dealer: %w", err))
	}

	if app.cfg.Credentials.Zeroconf.PersistCredentials {
		app.stateMu.Lock()
		app.state.Credentials.Username = next.sess.Username()
		app.state.Credentials.Data = next.sess.StoredCredentials()
		app.stateMu.Unlock()

		if err := app.persistState(); err != nil {
			app.log.WithError(err).Errorf("failed persisting the credentials of the account switched to")
		}
	}

	setSession(next)
	app.zeroconf.SetCurrentUser(next.sess.Username())

	app.log.WithField("username", librespot.ObfuscateUsername(next.sess.Username())).
		Infof("switched account without a restart after %dms", time.Since(start).Milliseconds())
	return nil
}

// switchAccountError is a failed switch as the API answers it: 403 when
// Spotify refuses the credential, or it logs in as another account.
func switchAccountError(err error) error {
	var apErr *ap.AccesspointLoginError
	var loginErr *login5.LoginError
	if errors.As(err, &apErr) || errors.As(err, &loginErr) || errors.Is(err, session.ErrCredentialAccountMismatch) {
		return fmt.Errorf("%w: %w", ErrForbidden, err)
	}
	return fmt.Errorf("failed switching account: %w", err)
}
