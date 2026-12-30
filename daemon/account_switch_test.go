//go:build test_integration

package daemon

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/devgianlu/go-librespot/ap"
	"github.com/devgianlu/go-librespot/login5"
	"github.com/devgianlu/go-librespot/session"
	"github.com/stretchr/testify/require"
)

func TestApiSwitchAccount(t *testing.T) {
	good := map[string]any{"username": " other ", "data": "YmxvYg=="}

	t.Run("forwards the credential", func(t *testing.T) {
		ts := newTestServer(t, okReply)

		resp := ts.do(http.MethodPost, "/account/switch", good)
		require.Equal(t, http.StatusOK, resp.StatusCode)

		req := ts.request()
		require.Equal(t, ApiRequestTypeSwitchAccount, req.Type)
		require.Equal(t, ApiSwitchAccount{Username: "other", Data: []byte("blob")}, req.Data)
	})

	t.Run("a refused credential is 403", func(t *testing.T) {
		ts := newTestServer(t, func(ApiRequest) (any, error) { return nil, switchAccountError(session.ErrCredentialAccountMismatch) })

		resp := ts.do(http.MethodPost, "/account/switch", good)
		require.Equal(t, http.StatusForbidden, resp.StatusCode)
	})

	for name, payload := range map[string]any{
		"no body":       nil,
		"no username":   map[string]any{"data": "YmxvYg=="},
		"no credential": map[string]any{"username": "other"},
	} {
		t.Run(name, func(t *testing.T) {
			ts := newTestServer(t, okReply)

			resp := ts.do(http.MethodPost, "/account/switch", payload)
			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
			ts.requireNoRequest()
		})
	}
}

func TestSwitchAccountError(t *testing.T) {
	for _, refused := range []error{&ap.AccesspointLoginError{}, &login5.LoginError{}} {
		var target interface{ Unwrap() []error }
		err := switchAccountError(fmt.Errorf("failed authenticating: %w", wrapped{refused}))
		require.ErrorIs(t, err, ErrForbidden)
		require.True(t, errors.As(err, &target))
	}
	require.NotErrorIs(t, switchAccountError(errors.New("network is down")), ErrForbidden)
}

// wrapped keeps the refusals' own Error, which reads their message, out of it.
type wrapped struct{ error }

func (w wrapped) Error() string { return "refused" }
func (w wrapped) Unwrap() error { return w.error }
