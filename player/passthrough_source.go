package player

import (
	"errors"
	"fmt"
	"io"
	"sync"
)

// Ogg page framing constants.
const (
	// oggHeaderFixedSize is the fixed part of an Ogg page header: capture
	// pattern through the segment-count byte. The segment table of up to 255
	// lacing values follows.
	oggHeaderFixedSize = 27

	// oggCapturePattern starts every Ogg page.
	oggCapturePattern = "OggS"

	// maxOggPageSize is the largest possible Ogg page: 27 fixed header
	// bytes, 255 segment-table bytes, and 255*255 payload bytes.
	maxOggPageSize = oggHeaderFixedSize + 255 + 255*255 // 65307
)

// passthroughSource hands out a track's raw Ogg/Vorbis bytes for the
// pipe_passthrough backend, bypassing the Vorbis decoder. The decrypted
// Spotify stream is a complete Ogg bitstream starting at offset 0, so it is
// written through untouched. Position is approximated from bytes consumed
// since the last jump.
//
// A seek cannot split a page, so it is located first (a checksum-valid page of
// the track's own stream whose granule is close to the wanted time, see
// oggseek.go) and then applied by ReadBytes at the next page boundary after
// the Vorbis header pages: the consumer receives whole pages only, the headers
// exactly once, and then the audio continues from the new page. The granule
// jump inside the same logical stream is how the consumer can tell.
//
// The source additionally tracks Ogg page framing on the bytes it serves, so
// the switching source can hand playback over to another track exactly at a
// page boundary instead of splicing a new stream into a half-written page.
type passthroughSource struct {
	r          *io.SectionReader
	size       int64
	durationMs int64

	mu  sync.Mutex
	pos int64 // offset of the next byte to serve

	// Page framing state. pageLeft counts the bytes of the current page not
	// yet served once the page's header has been parsed. At a boundary, hdr
	// accumulates header bytes (the header itself may straddle multiple
	// ReadBytes calls) until the page's total length is known. framingLost is
	// set when the capture pattern does not match; tracking then stops and
	// MidPage reports false, degrading handoffs to the old immediate-swap
	// behavior instead of stalling them forever.
	pageLeft    int
	hdr         []byte
	framingLost bool

	// Seek state. layout is probed on the first jump. pendingOff is the
	// offset of the page a requested jump lands on (-1: none pending) and
	// pendingMs its time; ReadBytes applies it at a page boundary. baseOff
	// and baseMs anchor the position estimate at the last applied jump.
	layout          oggStreamLayout
	layoutProbed    bool
	layoutErr       error
	pendingOff      int64
	pendingMs       int64
	baseOff, baseMs int64
}

func newPassthroughSource(r io.ReaderAt, size, durationMs int64) *passthroughSource {
	return &passthroughSource{
		r:          io.NewSectionReader(r, 0, size),
		size:       size,
		durationMs: durationMs,
		pendingOff: -1,
	}
}

func (p *passthroughSource) ReadBytes(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pendingOff >= 0 && !p.framingLost {
		b = p.approachJump(b)
	}
	n, err := p.r.Read(b)
	p.pos += int64(n)
	p.trackFraming(b[:n])
	return n, err
}

// approachJump applies a pending jump when the stream stands at a page
// boundary past the header pages, and otherwise caps the read so it ends
// exactly at the next boundary that can take it. Must be called with p.mu held.
func (p *passthroughSource) approachJump(b []byte) []byte {
	atBoundary := p.pageLeft == 0 && len(p.hdr) == 0
	switch {
	case atBoundary && p.pos >= p.layout.audioOff:
		if _, err := p.r.Seek(p.pendingOff, io.SeekStart); err == nil {
			p.pos = p.pendingOff
			p.baseOff, p.baseMs = p.pendingOff, p.pendingMs
		}
		p.pendingOff = -1
	case atBoundary:
		// Still serving the header pages: they go out whole, up to the
		// first audio page, which is a boundary.
		if rem := p.layout.audioOff - p.pos; rem < int64(len(b)) {
			b = b[:rem]
		}
	default:
		if rem := p.pageRemainingLocked(); rem > 0 && rem < len(b) {
			b = b[:rem]
		}
	}
	return b
}

// trackFraming advances the Ogg page framing state over a chunk of bytes that
// was just served. It is cheap for arbitrary read sizes: inside a page body it
// only decrements a counter; header parsing touches at most 27+255 bytes per
// page.
func (p *passthroughSource) trackFraming(b []byte) {
	if p.framingLost {
		return
	}

	for len(b) > 0 {
		if p.pageLeft > 0 {
			// Inside the current page's payload.
			n := min(p.pageLeft, len(b))
			p.pageLeft -= n
			b = b[n:]
			continue
		}

		// At a page boundary: accumulate header bytes until the page's total
		// length is known. Byte 26 holds the segment count; the segment table
		// of that many lacing values follows, and their sum is the payload
		// length.
		need := oggHeaderFixedSize - len(p.hdr)
		if len(p.hdr) >= oggHeaderFixedSize {
			need = oggHeaderFixedSize + int(p.hdr[26]) - len(p.hdr)
		}
		n := min(need, len(b))
		p.hdr = append(p.hdr, b[:n]...)
		b = b[n:]

		// Validate as much of the capture pattern as has arrived. Losing sync
		// means the byte counts cannot be trusted, so stop tracking rather
		// than mis-frame.
		if lim := min(len(p.hdr), len(oggCapturePattern)); string(p.hdr[:lim]) != oggCapturePattern[:lim] {
			p.framingLost = true
			p.hdr = nil
			return
		}

		if len(p.hdr) < oggHeaderFixedSize {
			continue // rest of the fixed header not served yet
		}
		segs := int(p.hdr[26])
		if len(p.hdr) < oggHeaderFixedSize+segs {
			continue // rest of the segment table not served yet
		}

		body := 0
		for _, v := range p.hdr[oggHeaderFixedSize:] {
			body += int(v)
		}
		p.pageLeft = body
		p.hdr = p.hdr[:0]
	}
}

// MidPage reports whether the raw stream currently stands inside an Ogg page,
// including a partially served page header. It is false exactly at page
// boundaries (and when framing was lost, so a handoff never stalls).
func (p *passthroughSource) MidPage() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.framingLost && (p.pageLeft > 0 || len(p.hdr) > 0)
}

// PageBytesRemaining returns the number of bytes known to remain before the
// next page boundary: the rest of the current page's payload, or, while the
// header is still being served, the bytes needed to complete the header.
// Capping reads at this value can therefore never overshoot a boundary, even
// though mid-header the page's full length is not yet known.
func (p *passthroughSource) PageBytesRemaining() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pageRemainingLocked()
}

func (p *passthroughSource) pageRemainingLocked() int {
	if p.framingLost {
		return 0
	}
	if p.pageLeft > 0 {
		return p.pageLeft
	}
	if len(p.hdr) == 0 {
		return 0
	}
	if len(p.hdr) >= oggHeaderFixedSize {
		return oggHeaderFixedSize + int(p.hdr[26]) - len(p.hdr)
	}
	return oggHeaderFixedSize - len(p.hdr)
}

// Read is never used in passthrough mode; it only satisfies AudioSource.
func (p *passthroughSource) Read([]float32) (int, error) { return 0, io.EOF }

func (p *passthroughSource) PositionMs() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.positionLocked()
}

// positionLocked is the position the listener is heading for: a pending jump's
// target as soon as it is accepted, else the time at the last jump plus the
// bytes served since, at the track's average byte rate.
func (p *passthroughSource) positionLocked() int64 {
	if p.pendingOff >= 0 {
		return p.pendingMs
	}
	if p.size <= 0 {
		return 0
	}
	pos := p.baseMs + (p.pos-p.baseOff)*p.durationMs/p.size
	return max(0, min(pos, p.durationMs))
}

// ErrPassthroughCannotSeek is returned when a mid-stream jump cannot be
// placed: the stream's framing was lost, or no page near the wanted time could
// be found. Callers that merely re-assert the current position (the daemon's
// seek-before-play) can treat it as non-fatal; see AppPlayer.play.
var ErrPassthroughCannotSeek = errors.New("passthrough source cannot seek mid-stream")

// seekToleranceMs is how far a requested position may differ from the current
// one and still count as "already there". The daemon re-asserts the state's
// position before every play, and that state position advances with the wall
// clock, so the request routinely arrives a few milliseconds past the
// source's actual position even though nothing needs to move.
const seekToleranceMs = 1000

// seekAccuracyMs is how close the located page must come to the wanted time
// before the search stops refining. Vorbis bitrates vary within a track, so
// the byte estimate alone can be seconds off.
const seekAccuracyMs = 750

func (p *passthroughSource) SetPositionMs(posMs int64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if posMs <= 0 {
		// A restart serves the stream again from its very first byte, BOS
		// and headers included, as it always did.
		_, err := p.r.Seek(0, io.SeekStart)
		p.pos = 0
		p.baseOff, p.baseMs = 0, 0
		p.pendingOff = -1
		// The stream starts over at a page boundary: reset the framing state.
		p.pageLeft = 0
		p.hdr = nil
		p.framingLost = false
		return err
	}
	// A seek that lands (within tolerance) on the position we are already at
	// is a no-op, not a failure: it does not ask the stream to move, it only
	// re-asserts where playback already is. The daemon does exactly this
	// before every play. Refusing it failed the whole play() call, so a
	// passthrough track loaded with a stored position of a few milliseconds
	// never started playing and the player advanced past it: one skip
	// audibly jumped two tracks (field trace 2026-08-01, "cannot seek to
	// 1ms" followed by zero audio pages).
	if d := posMs - p.positionLocked(); d >= -seekToleranceMs && d <= seekToleranceMs {
		return nil
	}
	if p.framingLost {
		return ErrPassthroughCannotSeek
	}
	if !p.layoutProbed {
		p.layoutProbed = true
		p.layout, p.layoutErr = probeOggLayout(p.r, p.size)
	}
	if p.layoutErr != nil {
		return fmt.Errorf("%w: %v", ErrPassthroughCannotSeek, p.layoutErr)
	}
	pg, err := p.locate(posMs)
	if err != nil {
		// Report a jump that cannot be placed as failed instead of
		// pretending it happened, so the controller (e.g. the Spotify app)
		// snaps back to the actual position.
		return fmt.Errorf("%w: %v", ErrPassthroughCannotSeek, err)
	}
	p.pendingOff = pg.off
	p.pendingMs = p.granuleMs(pg.granule)
	return nil
}

// granuleMs converts a page's granule (the sample count at the END of the
// page) to a track time, counted from the end of the first audio page so the
// track's first page reads as zero. One page is well under a second of audio.
func (p *passthroughSource) granuleMs(g int64) int64 {
	return max(0, (g-p.layout.audioGran)*1000/p.layout.rate)
}

// locate finds the page to jump to for posMs. The first guess is the byte
// offset at the track's average rate; each probe then corrects it by the time
// error it measured, at that same rate. Must be called with p.mu held.
func (p *passthroughSource) locate(posMs int64) (oggPageInfo, error) {
	lo := p.layout.audioOff
	span := p.size - lo
	if span <= 0 || p.durationMs <= 0 {
		return oggPageInfo{}, errNoOggPage
	}
	posMs = min(posMs, p.durationMs)
	est := lo + span*posMs/p.durationMs
	var best oggPageInfo
	bestErr := int64(-1)
	for range 6 {
		est = max(lo, min(est, p.size-1))
		pg, err := findOggAudioPage(p.r, p.size, est, p.layout.serial)
		if err != nil {
			if est == lo {
				break
			}
			// Past the last page: step back towards the audio start.
			est = lo + (est-lo)/2
			continue
		}
		diff := posMs - p.granuleMs(pg.granule)
		if abs := max(diff, -diff); bestErr < 0 || abs < bestErr {
			best, bestErr = pg, abs
		}
		if bestErr <= seekAccuracyMs {
			break
		}
		next := est + diff*span/p.durationMs
		if next == est {
			break
		}
		est = next
	}
	if bestErr < 0 {
		return oggPageInfo{}, errNoOggPage
	}
	return best, nil
}

func (p *passthroughSource) Close() error { return nil }
