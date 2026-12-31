//go:build test_unit

package daemon

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	librespot "github.com/devgianlu/go-librespot"
	"github.com/devgianlu/go-librespot/dealer"
	connectpb "github.com/devgianlu/go-librespot/proto/spotify/connectstate"
	"github.com/devgianlu/go-librespot/session"
	"github.com/devgianlu/go-librespot/tracks"
	"github.com/stretchr/testify/require"
)

const traceShowUri = "spotify:show:5CfCWKI5pZ28U0uOzXkDHe"

// warningLogger keeps the warnings logged through it.
type warningLogger struct {
	librespot.NullLogger
	warnings []string
}

func (l *warningLogger) Warnf(format string, args ...interface{}) {
	l.warnings = append(l.warnings, fmt.Sprintf(format, args...))
}

func (l *warningLogger) WithField(string, interface{}) librespot.Logger { return l }
func (l *warningLogger) WithError(error) librespot.Logger               { return l }

func traceEpisode(i int) string { return fmt.Sprintf("spotify:episode:%022d", i) }

// playShow sends a play command for a show of four episodes and returns the
// player, the episode it starts at, and the warnings logged on the way. The command goes
// through JSON, as it does off the dealer.
func playShow(t *testing.T, skipTo string, edit func(track *connectpb.ContextTrack)) (*AppPlayer, string, []string) {
	t.Helper()

	var episodes []*connectpb.ContextTrack
	for i := 1; i <= 4; i++ {
		track := &connectpb.ContextTrack{Uri: traceEpisode(i), Uid: fmt.Sprintf("e%d", i)}
		if edit != nil {
			edit(track)
		}
		episodes = append(episodes, track)
	}

	raw := json.RawMessage(fmt.Sprintf(`{"endpoint":"play","options":{"skip_to":%s}}`, skipTo))
	var req dealer.RequestPayload
	require.NoError(t, json.Unmarshal(raw, &req.Command))
	req.RawCommand = raw
	req.Command.PlayOrigin = &connectpb.PlayOrigin{}
	req.Command.Context = &connectpb.Context{
		Uri:   traceShowUri,
		Pages: []*connectpb.ContextPage{{Tracks: episodes}},
	}

	log := &warningLogger{}
	p := newTestAppPlayer(t)
	p.app.log = log
	p.sess = &session.Session{}

	require.NoError(t, p.handlePlayerCommand(req))
	runQueuedJob(t, p)
	return p, p.state.tracks.CurrentTrack().GetUri(), log.warnings
}

func skipWarning(warnings []string) string {
	for _, warning := range warnings {
		if strings.HasPrefix(warning, "play command asked for a track") {
			return warning
		}
	}
	return ""
}

func TestPlayAtHeldEpisodeLogsNoWarning(t *testing.T) {
	for _, skipTo := range []string{
		fmt.Sprintf(`{"track_uri":%q}`, traceEpisode(3)),
		`{"track_uri":"","track_uid":"e3"}`,
		`{"track_index":2}`,
	} {
		_, current, warnings := playShow(t, skipTo, nil)
		require.Equal(t, traceEpisode(3), current, skipTo)
		require.Empty(t, skipWarning(warnings), skipTo)
	}
}

// A track named by uid alone cannot be played without the context: the context
// plays from its start, whatever index came along. The warning names what was
// asked for, including fields the daemon does not know, and what is played.
func TestPlayAtUnknownUidStartsAtTheFirstEpisode(t *testing.T) {
	p, current, warnings := playShow(t, `{"track_uri":"","track_uid":"other","track_index":2,"page_index":1}`, nil)
	require.Equal(t, traceEpisode(1), current)
	require.Equal(t, uint32(0), p.state.player.Index.Track)
	require.Len(t, p.loader.queue, 1)
	require.Equal(t, "load "+traceEpisode(1), p.loader.queue[0].name)

	warning := skipWarning(warnings)
	require.Contains(t, warning, "starting at the first one instead")
	require.Contains(t, warning, "context "+traceShowUri)
	require.Contains(t, warning, `skip_to {"track_uri":"","track_uid":"other","track_index":2,"page_index":1}`)
	require.Contains(t, warning, fmt.Sprintf(`picked (uri: %q, uid: "e1")`, traceEpisode(1)))
	require.Contains(t, warning, "walked 4 tracks (with uri: 4, uid: 4, gid: 0)")
	require.Contains(t, warning, "sent along 1 pages with 4 tracks (matching: none)")
}

// The same goes for a uri that names nothing playable.
func TestPlayAtUnplayableUriStartsAtTheFirstEpisode(t *testing.T) {
	for _, uri := range []string{traceShowUri, "spotify:local:a:b:c:1", "nonsense"} {
		_, current, warnings := playShow(t, fmt.Sprintf(`{"track_uri":%q}`, uri), nil)
		require.Equal(t, traceEpisode(1), current, uri)
		require.Contains(t, skipWarning(warnings), "starting at the first one instead", uri)
	}
}

// A context may name its tracks by gid only.
func TestPlayAtEpisodeKnownByGid(t *testing.T) {
	p, current, warnings := playShow(t, fmt.Sprintf(`{"track_uri":%q}`, traceEpisode(3)), func(track *connectpb.ContextTrack) {
		id, err := librespot.SpotifyIdFromUri(track.Uri)
		require.NoError(t, err)
		track.Uri, track.Uid, track.Gid = "", "", id.Id()
	})
	require.Equal(t, traceEpisode(3), current)
	require.Equal(t, uint32(2), p.state.player.Index.Track)
	require.Empty(t, skipWarning(warnings))
}

// A malformed gid is no match, and no reason to panic.
func TestPlayIgnoresMalformedGids(t *testing.T) {
	_, current, _ := playShow(t, fmt.Sprintf(`{"track_uri":%q}`, traceEpisode(3)), func(track *connectpb.ContextTrack) {
		track.Gid = []byte{1, 2}
	})
	require.Equal(t, traceEpisode(3), current)
}

// An episode the context lacks is played anyway, ahead of the context. Once it
// ends, playback goes on with the context from its first episode, in order.
func TestPlayAtMissingEpisodePlaysItAheadOfTheContext(t *testing.T) {
	p, current, warnings := playShow(t, fmt.Sprintf(`{"track_uri":%q,"track_uid":"other"}`, traceEpisode(9)), nil)
	require.Equal(t, traceEpisode(9), current)
	require.Contains(t, skipWarning(warnings), "playing it ahead of the context")

	require.Equal(t, traceEpisode(9), p.state.player.Track.Uri)
	require.Equal(t, traceShowUri, p.state.player.ContextUri)
	require.Empty(t, p.state.player.PrevTracks)
	require.Len(t, p.state.player.NextTracks, 4)
	require.Len(t, p.loader.queue, 1)
	require.Equal(t, "load "+traceEpisode(9), p.loader.queue[0].name)
	p.loader.queue = nil

	for i := 1; i <= 2; i++ {
		// What the end of a track does.
		p.advanceNext(false, false, 0, func(bool, error) {})
		runQueuedJob(t, p)

		require.Equal(t, traceEpisode(i), p.state.player.Track.Uri)
		require.False(t, p.state.player.IsPaused)
		require.Len(t, p.loader.queue, 1)
		require.Equal(t, "load "+traceEpisode(i), p.loader.queue[0].name)
		p.loader.queue = nil
	}
}

// Shuffle keeps the missing episode first, with the whole context behind it.
func TestPlayAtMissingEpisodeWithShuffle(t *testing.T) {
	list, snap, err := resolveShowAt(t, traceEpisode(9), true)
	require.NoError(t, err)
	require.Equal(t, traceEpisode(9), list.CurrentTrack().Uri)

	var next []string
	for _, track := range snap.Next {
		next = append(next, track.Uri)
	}
	require.ElementsMatch(t, []string{traceEpisode(1), traceEpisode(2), traceEpisode(3), traceEpisode(4)}, next)
}

func resolveShowAt(t *testing.T, uri string, shuffle bool) (*tracks.List, *tracks.Snapshot, error) {
	t.Helper()

	var req dealer.RequestPayload
	req.Command.Options.SkipTo.TrackUri = uri
	req.Command.Context = &connectpb.Context{Uri: traceShowUri, Pages: []*connectpb.ContextPage{{}}}
	for i := 1; i <= 4; i++ {
		page := req.Command.Context.Pages[0]
		page.Tracks = append(page.Tracks, &connectpb.ContextTrack{Uri: traceEpisode(i)})
	}

	trace := newSkipTrace(req)
	return resolveContext(t.Context(), &librespot.NullLogger{}, nil, req.Command.Context, trace.watch(trace.matches), trace, shuffle, nil)
}

func TestRawSkipToIsBounded(t *testing.T) {
	var req dealer.RequestPayload
	req.RawCommand = json.RawMessage(fmt.Sprintf(`{"options":{"skip_to":{"x":%q}}}`, strings.Repeat("a", 4096)))
	require.Len(t, rawSkipTo(req), maxLoggedSkipTo+len("..."))

	// With no raw command to quote, the modeled fields have to do.
	req.RawCommand = nil
	req.Command.Options.SkipTo.TrackUid = "u1"
	require.Contains(t, rawSkipTo(req), `"track_uid":"u1"`)
}
