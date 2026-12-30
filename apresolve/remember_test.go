//go:build test_unit

package apresolve

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	librespot "github.com/devgianlu/go-librespot"
	"github.com/stretchr/testify/require"
)

type memStore struct {
	data  []byte
	err   error
	saves int
}

func (s *memStore) LoadEndpoints() ([]byte, error) { return s.data, s.err }

func (s *memStore) SaveEndpoints(data []byte) error {
	s.data = data
	s.saves++
	return nil
}

const (
	oldEndpoints = `{"accesspoint":["old:4070"],"dealer":["old-dealer:443"],"spclient":["old-sp:443"]}`
	newEndpoints = `{"accesspoint":["new1:4070","new2:4070"],"dealer":["new-dealer:443"],"spclient":["new-sp:443"]}`
)

// directory is a resolver on a stub that answers with status once release is
// closed.
func directory(t *testing.T, store Store, status int) (r *ApResolver, release chan struct{}) {
	t.Helper()
	release = make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		w.WriteHeader(status)
		_, _ = w.Write([]byte(newEndpoints))
	}))
	t.Cleanup(srv.Close)

	r = NewApResolver(&librespot.NullLogger{}, srv.Client(), nil)
	r.baseUrl, _ = url.Parse(srv.URL)
	r.UseStore(store)
	return r, release
}

func TestRememberedAccesspointDoesNotWaitForTheDirectory(t *testing.T) {
	ctx := context.Background()
	store := &memStore{data: []byte(oldEndpoints)}
	r, release := directory(t, store, http.StatusOK)

	require.NoError(t, r.FetchAhead(ctx))
	ap, err := r.GetAccesspoint(ctx)
	require.NoError(t, err)
	require.Equal(t, "old:4070", ap(ctx), "handed out while the directory is still silent")

	// The remembered one did not work: from here on the directory decides.
	go func() {
		time.Sleep(20 * time.Millisecond)
		close(release)
	}()
	require.Equal(t, "new1:4070", ap(ctx))
	require.Equal(t, "new2:4070", ap(ctx))

	// Dialled once each, so they come from the directory as well.
	dealer, err := r.GetDealer(ctx)
	require.NoError(t, err)
	require.Equal(t, "new-dealer:443", dealer(ctx))
	sp, err := r.GetSpclient(ctx)
	require.NoError(t, err)
	require.Equal(t, "new-sp:443", sp(ctx))

	require.JSONEq(t, newEndpoints, string(store.data))
	require.Equal(t, 1, store.saves)

	// A later session of the same run has the directory's answer.
	ap, err = r.GetAccesspoint(ctx)
	require.NoError(t, err)
	require.Equal(t, "new1:4070", ap(ctx))
}

func TestRememberedEndpointsStandInForAnUnreachableDirectory(t *testing.T) {
	ctx := context.Background()
	store := &memStore{data: []byte(oldEndpoints)}
	r, release := directory(t, store, http.StatusBadGateway)
	close(release)

	require.NoError(t, r.FetchAhead(ctx))
	dealer, err := r.GetDealer(ctx)
	require.NoError(t, err)
	require.Equal(t, "old-dealer:443", dealer(ctx))
	require.Zero(t, store.saves)
}

func TestWithoutRememberedEndpointsTheDirectoryIsWaitedFor(t *testing.T) {
	for name, store := range map[string]*memStore{
		"nothing stored": {},
		"unreadable":     {data: []byte("{")},
		"incomplete":     {data: []byte(`{"accesspoint":["old:4070"]}`)},
		"load fails":     {err: errors.New("no flash")},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			r, release := directory(t, store, http.StatusOK)
			close(release)

			require.NoError(t, r.FetchAhead(ctx))
			ap, err := r.GetAccesspoint(ctx)
			require.NoError(t, err)
			require.Equal(t, "new1:4070", ap(ctx))
			require.JSONEq(t, newEndpoints, string(store.data))
		})
	}

	t.Run("directory unreachable", func(t *testing.T) {
		r, release := directory(t, &memStore{}, http.StatusBadGateway)
		close(release)
		require.Error(t, r.FetchAhead(context.Background()))
	})
}

func TestReorderedEndpointsAreNotStoredAgain(t *testing.T) {
	store := &memStore{data: []byte(`{"accesspoint":["new2:4070","new1:4070"],"dealer":["new-dealer:443"],"spclient":["new-sp:443"]}`)}
	r, release := directory(t, store, http.StatusOK)
	close(release)

	require.NoError(t, r.FetchAhead(context.Background()))
	_, err := r.GetDealer(context.Background())
	require.NoError(t, err)
	require.Zero(t, store.saves)
}

// A daemon that has been up for hours switches the account with the endpoints
// it has; the directory is asked again behind the login's back.
func TestExpiredEndpointsDoNotHoldUpALogin(t *testing.T) {
	ctx := context.Background()
	r, release := directory(t, &memStore{}, http.StatusOK)
	past := time.Now().Add(-time.Minute)
	for typ, addr := range map[endpointType]string{
		endpointTypeAccesspoint: "ap:4070", endpointTypeDealer: "dealer:443", endpointTypeSpclient: "sp:443",
	} {
		r.endpoints[typ], r.endpointsExp[typ] = []string{addr}, past
	}

	ap, err := r.GetAccesspoint(ctx)
	require.NoError(t, err)
	require.Equal(t, "ap:4070", ap(ctx))
	sp, err := r.GetSpclient(ctx)
	require.NoError(t, err)
	require.Equal(t, "sp:443", sp(ctx))

	close(release)
	require.Equal(t, "new1:4070", ap(ctx), "the one it had did not work, so the directory is waited for")
	dealer, err := r.GetDealer(ctx)
	require.NoError(t, err)
	require.Equal(t, "new-dealer:443", dealer(ctx))
}

// The directory is not asked once more by every endpoint after it failed.
func TestFailedDirectoryIsAskedOnce(t *testing.T) {
	ctx := context.Background()
	r, release := directory(t, &memStore{data: []byte(oldEndpoints)}, http.StatusBadGateway)
	close(release)
	require.NoError(t, r.FetchAhead(ctx))
	r.waitPending(ctx)

	r.client = &http.Client{Transport: noTransport{t}}
	for want, get := range map[string]func(context.Context) (librespot.GetAddressFunc, error){
		"old:4070": r.GetAccesspoint, "old-dealer:443": r.GetDealer, "old-sp:443": r.GetSpclient,
	} {
		addr, err := get(ctx)
		require.NoError(t, err)
		require.Equal(t, want, addr(ctx))
	}
}

type noTransport struct{ t *testing.T }

func (n noTransport) RoundTrip(*http.Request) (*http.Response, error) {
	n.t.Error("the directory was asked again")
	return nil, errors.New("asked again")
}
