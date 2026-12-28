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
// episode it starts at, with the warnings logged on the way. The command goes
// through JSON, as it does off the dealer.
func playShow(t *testing.T, skipTo string, edit func(track *connectpb.ContextTrack)) (string, []string) {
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
	return p.state.tracks.CurrentTrack().GetUri(), log.warnings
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
		current, warnings := playShow(t, skipTo, nil)
		require.Equal(t, traceEpisode(3), current, skipTo)
		require.Empty(t, skipWarning(warnings), skipTo)
	}
}

// A miss names what was asked for, including fields the daemon does not know,
// and what is played in its place.
func TestPlayAtMissingEpisodeLogsTheCommand(t *testing.T) {
	current, warnings := playShow(t, `{"track_uri":"","track_uid":"other","track_index":2,"page_index":1}`, nil)
	require.Equal(t, traceEpisode(1), current)

	warning := skipWarning(warnings)
	require.Contains(t, warning, "context "+traceShowUri)
	require.Contains(t, warning, `skip_to {"track_uri":"","track_uid":"other","track_index":2,"page_index":1}`)
	require.Contains(t, warning, fmt.Sprintf(`picked (uri: %q, uid: "e1")`, traceEpisode(1)))
	require.Contains(t, warning, "walked 4 tracks (with uri: 4, uid: 4, gid: 0, matching by uri, uid or gid: none)")
	require.Contains(t, warning, "sent along 1 pages with 4 tracks (matching: none)")
}

// A context naming its tracks by gid only holds the episode, yet the search
// goes by uri: the warning tells that case apart from an episode that is absent.
func TestPlayAtEpisodeKnownByGidLogsTheMatch(t *testing.T) {
	_, warnings := playShow(t, fmt.Sprintf(`{"track_uri":%q}`, traceEpisode(3)), func(track *connectpb.ContextTrack) {
		id, err := librespot.SpotifyIdFromUri(track.Uri)
		require.NoError(t, err)
		track.Uri, track.Uid, track.Gid = "", "", id.Id()
	})

	warning := skipWarning(warnings)
	require.Contains(t, warning, "with uri: 0, uid: 0, gid: 4, matching by uri, uid or gid: #2")
	require.Contains(t, warning, `sent along 1 pages with 4 tracks (matching: #2 (uri: "", uid: "", gid: true))`)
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
