//go:build test_unit

package daemon

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/devgianlu/go-librespot/login5"
	pb "github.com/devgianlu/go-librespot/proto/spotify/login5/v3"
	"github.com/devgianlu/go-librespot/session"
	"github.com/stretchr/testify/require"
)

// The mint runs off the loop and answers with the other account's token. What
// it is handed is exactly what the caller sent.
func TestTokenForAccountMintsWithTheCredential(t *testing.T) {
	var gotUser string
	var gotData []byte
	accountTokenMinterOverride = func(_ context.Context, username string, data []byte) (string, error) {
		gotUser, gotData = username, data
		return "other-token", nil
	}
	t.Cleanup(func() { accountTokenMinterOverride = nil })

	p := newTestAppPlayer(t)
	p.ctx = context.Background()
	req, wait := NewApiRequest(ApiRequestTypeTokenForAccount, ApiTokenForAccount{Username: "other", Data: []byte("blob")})
	_, err := p.handleApiRequest(req)
	require.ErrorIs(t, err, errReplyDeferred)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := wait(ctx)
	require.NoError(t, err)
	require.Equal(t, "other-token", resp.(*ApiToken).Token)
	require.Equal(t, "other", gotUser)
	require.Equal(t, []byte("blob"), gotData)
}

// A credential Spotify refuses, or one that logs in as somebody else, is the
// caller's problem and answers 403; anything else is an ordinary failure.
func TestTokenForAccountReply(t *testing.T) {
	_, err := tokenForAccountReply("", &login5.LoginError{Code: pb.LoginError_INVALID_CREDENTIALS})
	require.ErrorIs(t, err, ErrForbidden)

	_, err = tokenForAccountReply("", session.ErrCredentialAccountMismatch)
	require.ErrorIs(t, err, ErrForbidden)

	_, err = tokenForAccountReply("", errors.New("network down"))
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrForbidden)

	_, err = tokenForAccountReply("", nil)
	require.Error(t, err, "an empty token is no answer")

	resp, err := tokenForAccountReply("tok", nil)
	require.NoError(t, err)
	require.Equal(t, "tok", resp.(*ApiToken).Token)
}

// GET / lists the endpoint, so a client can tell this build from one that
// would answer the path 404.
func TestApiRootListsTokenForAccount(t *testing.T) {
	require.Contains(t, newApiRoot(false).Features, ApiFeatureTokenForAccount)
}
