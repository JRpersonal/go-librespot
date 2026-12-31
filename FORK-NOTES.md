# Fork notes

Fork of [devgianlu/go-librespot](https://github.com/devgianlu/go-librespot)
for the SoundTouch Reborn project
(https://github.com/JRpersonal/streborn).

## pipe_passthrough backend

Writes the raw Ogg/Vorbis bitstream to the output pipe untouched instead of
decoded PCM, so a downstream consumer (a hardware decoder) does the decoding.
Enable with `audio_backend: pipe_passthrough` (`audio_output_pipe` must be
set as for the pipe backend; `audio_output_pipe_format` does not apply).

Deprecated alias: the feature used to be a mode of the pipe backend, enabled
with `audio_backend: pipe` + `audio_output_pipe_passthrough: true`. That
combination is still accepted and is normalized to the `pipe_passthrough`
backend at config load, with a deprecation warning in the log.

Why: on weak ARM hardware that decodes Vorbis natively (the Bose SoundTouch
speakers STR revives), decoding to float32 PCM in go-librespot and re-streaming
PCM wastes CPU and bandwidth; passing the original Ogg through roughly halves CPU
on the box.

Caveats: no volume scaling / normalisation in passthrough (the stream is
untouched, use `external_volume` + downstream volume); seeking is limited to a
restart (a mid-stream seek is reported as an error so controllers snap back to
the real position); crossfade is disabled under passthrough (mixing requires
decoded samples); named-pipe output only; Ogg/Vorbis only (no FLAC
passthrough).

## Robustness fixes on top of upstream

Candidates for upstreaming; kept as focused commits:

- spclient: the retry closure re-arms the request body on every attempt.
  Previously a retried request (401 token refresh, 5xx, network error) was
  sent with an empty body ("400 Missing payload", upstream issue #300).
- spclient/daemon: the connect-state PUT is bounded by its own deadline and
  the request retry budget is capped, so the daemon's single event loop can
  no longer block for minutes behind a wedged network.
- daemon: a failed state PUT (timeout, 5xx, network) keeps the state dirty
  and re-arms the coalescing timer with growing backoff, so the latest state
  converges instead of being lost.
- daemon: closed receiver channels are set to nil in the Run loop select
  instead of being re-selected, which busy-spun at 100% CPU.
- dealer: reconnection never gives up (capped interval instead of a
  ~15 minute budget) and runs with a real timeout context.
- dealer: the first connect of a new session gets two quick retries
  (0.5 s, 1.5 s). One EOF during the websocket handshake used to close the
  whole session, and the Spotify app re-sent its zeroconf login only about
  30 seconds later, so switching playback to the device took that long.
- tracks: a paged list whose pages could not be fetched no longer panics with
  "invalid paged list position: -1" (upstream issue #324); the daemon stops
  playback cleanly instead.
- audio: the chunked reader releases chunks the read position has long passed
  instead of holding the whole encrypted file until the track ends. Measured
  growth was about 1.5 MB of RSS per MB of audio, released only at the track
  change; a single 61 minute track drove a SoundTouch 20 from 29 MB free to
  3.8 MB free in 18 minutes. A window of 4 chunks (1 MiB) behind the position
  is kept for short backward seeks, the prefetch ahead is untouched, and a
  released chunk is re-downloaded transparently. Disabled while an OnComplete
  callback is registered, because that path re-reads the whole file to fill the
  audio cache.

## API additions

- `GET /status` carries `product_type` ("premium", "free", ...), taken from
  the ProductInfo packet the access point sends at login. It is absent until
  that packet has arrived. The value lives on the per-session player, so it
  always belongs to the account in `username`. STR reads it instead of the
  Web API `GET /v1/me`, which answers 429/503 for long stretches.
- `POST /player/play` takes an optional `shuffle_context`. It sets the shuffle
  option before the context loads, so `true` starts on a random track with a
  single load and `false` starts in order whatever an earlier play left on.
  Absent keeps the current setting, as before. Setting shuffle through
  `/player/shuffle_context` first does not do this: that endpoint only acts on
  a loaded context, and it starts a reorder walk of the OLD list that the play
  then has to wait for. STR loaded paused, toggled shuffle and skipped once,
  which showed the playlist's first song in the Spotify app before the pick.
- `GET /` carries `features`, the optional API behaviour this build supports
  (`play_shuffle_context` for the above), answered with or without a session.
  An older build decodes unknown request fields away silently, so a client
  checks this before relying on one.
- `POST /token/account` (`{"username": ..., "data": <base64>}`) mints an
  access token for ANOTHER account from its stored credential (the reusable
  blob the daemon persists as `credentials`), on a Login5 of its own
  (`login5.Login5.Fork`) with the session's device id and client token. The
  session is not touched: no access point connection, no Connect device for
  the other account, nothing persisted. 403 when Spotify refuses the
  credential or it logs in as another account, 204 without a session. Listed
  in `features` as `token_for_account`. STR uses it to ask the Web API
  (`GET /v1/me/player`) whether another household account is playing on one
  of its own devices before a preset key switches the daemon to it, so a key
  press does not stop that person's phone.
- `POST /account/switch` (`{"username": ..., "data": <base64>}`) logs the
  running daemon in as another account from its stored credential. STR used to
  swap the credential in `state.json` and restart the process, which costs
  about five seconds on a speaker; the process start, the endpoint directory
  and the first TLS handshake are most of it. The new account is logged in
  before the old session is torn down, so a failure changes nothing and the
  client can still restart. Zeroconf mode only. Listed in `features` as
  `switch_account`.

## Remembered endpoints

The endpoint directory (apresolve.spotify.com) is the first request of every
start and takes two to three seconds on a speaker, with the login waiting for
it. Its last answer is kept in `endpoints.json` next to `state.json`. The next
start dials the remembered accesspoint at once and asks the directory in the
background. The remembered one is tried once, for ten seconds at most;
every further attempt, the dealer and the spclient wait for the directory. In
a running daemon expired endpoints stay in use while they are asked for again. If
the directory is unreachable the remembered endpoints stand in for it. Delete
the file to go back to a start that waits.

## Merging upstream: what has to be checked by hand

The passthrough work is spread across files upstream also changes, and a clean
merge is not proof that it survived. Twice now an upstream restructure has
silently taken a piece of it out, and both times the symptom reached a living
room before anyone noticed.

After every upstream merge, confirm each of these on the merged tree:

1. `normalizeAudioBackend` still runs in `loadCLIConfig`. Deployed speakers
   send the deprecated `audio_backend: pipe` + `audio_output_pipe_passthrough:
   true` form, so losing the alias breaks Spotify on every box at once.
2. Every caller of a seek tolerates `ErrPassthroughCannotSeek`. There are three
   (`player.NewStream`, `fetchTrack`, and the seek before play); the explicit
   user seek in `seek()` deliberately does NOT. The 2026-09 merge re-introduced
   a hard error in `fetchTrack`, which is the "only one song plays" bug: the
   player prefetches near the end of nearly every track, and the advance
   carries a small position.
3. `player/source.go` still hands a passthrough source over only at an Ogg page
   boundary, and `crossfadeSamples` is still zeroed under passthrough.
4. DJ narration is still skipped under passthrough (`daemon/narration.go`).
   Narration is decoded PCM and cannot be spliced into a raw Ogg stream.
5. Anything upstream adds that caches per track is sized for a desktop. STR
   pins those off from its side, but check what a new default would cost on a
   box with about 35 MB of RAM.

And then listen to a real speaker through two track changes. The build passing
and the tests passing have both been true while the audio was wrong.

Everything else tracks upstream.
