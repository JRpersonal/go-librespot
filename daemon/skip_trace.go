package daemon

import (
	"encoding/json"
	"fmt"

	librespot "github.com/devgianlu/go-librespot"
	"github.com/devgianlu/go-librespot/dealer"
	connectpb "github.com/devgianlu/go-librespot/proto/spotify/connectstate"
	"github.com/devgianlu/go-librespot/tracks"
)

// maxLoggedSkipTo bounds how much of a skip_to object ends up in a log line.
const maxLoggedSkipTo = 512

// skipTrace follows the search for the track a play command asked to start at.
// When the context does not hold it, a track named by uri is played ahead of the
// context, but one named by uid or index cannot be: playback starts at the
// context's first track, which the listener sees as the wrong one playing. The
// trace then says what the command carried and what the context looked like,
// neither of which can be told from the context's uri alone.
//
// The walk runs on the loader lane, after the command has been handled, so
// everything about the command is recorded up front.
type skipTrace struct {
	skipTo     string // as received, unmodeled fields included
	contextUri string

	// Whether the tracks sent along with the command name the wanted one, and
	// how many pages and tracks those were.
	sentPages  int
	sentTracks int
	sentMatch  string

	wanted  *connectpb.ContextTrack // what skip_to names, by uri and uid
	compare func(*connectpb.ContextTrack) bool

	found   bool
	walked  int
	withUri int
	withUid int
	withGid int
}

func newSkipTrace(req dealer.RequestPayload) *skipTrace {
	wanted := &connectpb.ContextTrack{
		Uri: req.Command.Options.SkipTo.TrackUri,
		Uid: req.Command.Options.SkipTo.TrackUid,
	}
	typ := librespot.InferSpotifyIdTypeFromContext(req.Command.Context)

	t := &skipTrace{
		skipTo:     rawSkipTo(req),
		contextUri: req.Command.Context.GetUri(),
		sentPages:  len(req.Command.Context.GetPages()),
		sentMatch:  "none",
		wanted:     wanted,
		compare:    tracks.ContextTrackComparator(typ, wanted),
	}

	for _, page := range req.Command.Context.GetPages() {
		for _, track := range page.GetTracks() {
			if t.sentMatch == "none" && t.matches(track) {
				t.sentMatch = fmt.Sprintf("#%d %s", t.sentTracks, describeTrack(track))
			}
			t.sentTracks++
		}
	}

	return t
}

// matches reports whether track is the one skip_to names, by uid, uri or gid. A
// command naming it by index only matches nothing here.
func (t *skipTrace) matches(track *connectpb.ContextTrack) bool {
	if len(track.Gid) > 0 && len(track.Gid) != 16 {
		// The comparator panics on a malformed gid.
		track = &connectpb.ContextTrack{Uri: track.Uri, Uid: track.Uid}
	}
	return t.compare(track)
}

// missing returns the track to play when the context does not hold the wanted
// one. That takes a uri that can be played: a uid or an index means nothing
// outside the context, and nil then leaves playback to start at its first
// track. Safe on a nil trace.
func (t *skipTrace) missing() *connectpb.ContextTrack {
	if t == nil {
		return nil
	}

	id, err := librespot.SpotifyIdFromUri(t.wanted.Uri)
	if err != nil || (id.Type() != librespot.SpotifyIdTypeTrack && id.Type() != librespot.SpotifyIdTypeEpisode) {
		return nil
	}
	return t.wanted
}

// rawSkipTo returns the command's skip_to as it was sent, so that a field we
// do not model shows up, falling back to the fields we do.
func rawSkipTo(req dealer.RequestPayload) string {
	var command struct {
		Options struct {
			SkipTo json.RawMessage `json:"skip_to"`
		} `json:"options"`
	}
	_ = json.Unmarshal(req.RawCommand, &command)

	raw := []byte(command.Options.SkipTo)
	if len(raw) == 0 {
		raw, _ = json.Marshal(req.Command.Options.SkipTo)
	}
	if len(raw) > maxLoggedSkipTo {
		return string(raw[:maxLoggedSkipTo]) + "..."
	}
	return string(raw)
}

func describeTrack(track *connectpb.ContextTrack) string {
	return fmt.Sprintf("(uri: %q, uid: %q, gid: %t)", track.Uri, track.Uid, len(track.Gid) > 0)
}

// watch wraps the search so that the trace sees every track it is offered.
func (t *skipTrace) watch(f skipToFunc) skipToFunc {
	return func(track *connectpb.ContextTrack) bool {
		if len(track.Uri) > 0 {
			t.withUri++
		}
		if len(track.Uid) > 0 {
			t.withUid++
		}
		if len(track.Gid) > 0 {
			t.withGid++
		}
		t.walked++

		t.found = f(track)
		return t.found
	}
}

// report logs where the search ended: at debug level when it found the track,
// as a warning when playback starts somewhere else. Safe on a nil trace.
func (t *skipTrace) report(log librespot.Logger, list *tracks.List) {
	if t == nil {
		return
	}

	current := list.CurrentTrack()
	if t.found {
		log.Debugf("play command starts at %s, #%d of context %s", current.GetUri(), t.walked-1, t.contextUri)
		return
	}

	outcome := "starting at the first one instead"
	if t.missing() != nil {
		outcome = "playing it ahead of the context"
	}

	log.Warnf("play command asked for a track its context does not hold, %s: "+
		"context %s, skip_to %s, picked (uri: %q, uid: %q), "+
		"walked %d tracks (with uri: %d, uid: %d, gid: %d), "+
		"sent along %d pages with %d tracks (matching: %s)",
		outcome, t.contextUri, t.skipTo, current.GetUri(), current.GetUid(),
		t.walked, t.withUri, t.withUid, t.withGid,
		t.sentPages, t.sentTracks, t.sentMatch)
}
