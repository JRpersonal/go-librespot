//go:build test_unit

package main

import (
	"path/filepath"
	"testing"

	librespot "github.com/devgianlu/go-librespot"
	"github.com/stretchr/testify/require"
)

func TestFileStateStoreSaveReplacesExisting(t *testing.T) {
	dir := t.TempDir()
	store := NewFileStateStore(filepath.Join(dir, "state.json"), filepath.Join(dir, "credentials.json"), &librespot.NullLogger{})

	first := &librespot.AppState{}
	first.DeviceId = "device-1"
	require.NoError(t, store.Save(first))

	loaded, err := store.Load()
	require.NoError(t, err)
	require.Equal(t, "device-1", loaded.DeviceId)

	second := &librespot.AppState{}
	second.DeviceId = "device-2"
	require.NoError(t, store.Save(second))

	loaded, err = store.Load()
	require.NoError(t, err)
	require.Equal(t, "device-2", loaded.DeviceId)
}

// The endpoints live in a file of their own, so storing them never writes the
// state, whose credentials a controller may be swapping meanwhile.
func TestFileStateStoreRemembersEndpoints(t *testing.T) {
	dir := t.TempDir()
	store := NewFileStateStore(filepath.Join(dir, "state.json"), "", &librespot.NullLogger{})

	data, err := store.LoadEndpoints()
	require.NoError(t, err)
	require.Empty(t, data)

	require.NoError(t, store.SaveEndpoints([]byte(`{"accesspoint":["ap1:443"]}`)))
	data, err = store.LoadEndpoints()
	require.NoError(t, err)
	require.JSONEq(t, `{"accesspoint":["ap1:443"]}`, string(data))
	require.NoFileExists(t, filepath.Join(dir, "state.json"))
}
