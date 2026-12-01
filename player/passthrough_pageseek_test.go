//go:build test_unit

package player

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

// A synthetic Vorbis-shaped Ogg track with real checksums: a BOS page carrying
// an identification header (44.1 kHz), two more header pages with granule 0,
// then audio pages of seekTestPageMs each with growing granules. Page bodies
// vary in size like a real VBR stream, and some carry a stray "OggS" so the
// locator must rely on the checksum, not the capture pattern.

const (
	seekTestRate   = 44100
	seekTestSerial = 0x5eed
	seekTestPageMs = 250
)

func seekTestPage(flags byte, gran int64, seq uint32, body []byte) []byte {
	var lacing []byte
	rem := len(body)
	for rem >= 255 {
		lacing = append(lacing, 255)
		rem -= 255
	}
	lacing = append(lacing, byte(rem))
	page := make([]byte, oggHeaderFixedSize, oggHeaderFixedSize+len(lacing)+len(body))
	copy(page, "OggS")
	page[5] = flags
	binary.LittleEndian.PutUint64(page[6:14], uint64(gran))
	binary.LittleEndian.PutUint32(page[14:18], seekTestSerial)
	binary.LittleEndian.PutUint32(page[18:22], seq)
	page[26] = byte(len(lacing))
	page = append(page, lacing...)
	page = append(page, body...)
	binary.LittleEndian.PutUint32(page[22:26], oggPageCRC(page))
	return page
}

type seekTestTrack struct {
	data     []byte
	audioOff int64
	pageOffs []int64 // audio page offsets
	pageGran []int64
}

func buildSeekTestTrack(audioPages int) seekTestTrack {
	var tr seekTestTrack
	id := make([]byte, 30)
	id[0] = 1
	copy(id[1:], "vorbis")
	id[11] = 2
	binary.LittleEndian.PutUint32(id[12:16], seekTestRate)
	tr.data = append(tr.data, seekTestPage(0x02, 0, 0, id)...)
	tr.data = append(tr.data, seekTestPage(0, 0, 1, append([]byte{3}, []byte("vorbis comment")...))...)
	tr.data = append(tr.data, seekTestPage(0, 0, 2, append([]byte{5}, bytes.Repeat([]byte{0xab}, 600)...))...)
	tr.audioOff = int64(len(tr.data))
	gran := int64(0)
	for i := range audioPages {
		gran += seekTestRate * seekTestPageMs / 1000
		size := 900 + (i*7919)%1400 // uneven, like VBR
		body := bytes.Repeat([]byte{byte(i)}, size)
		if i%5 == 3 {
			copy(body[100:], "OggS\x00\x00garbage") // a capture pattern that is no page
		}
		tr.pageOffs = append(tr.pageOffs, int64(len(tr.data)))
		tr.pageGran = append(tr.pageGran, gran)
		tr.data = append(tr.data, seekTestPage(0, gran, uint32(3+i), body)...)
	}
	return tr
}

func (tr seekTestTrack) durationMs() int64 {
	return int64(len(tr.pageOffs)) * seekTestPageMs
}

// readAllPassthrough drains the source in chunks of the given size.
func readAllPassthrough(t *testing.T, p *passthroughSource, chunk int) []byte {
	t.Helper()
	var out []byte
	buf := make([]byte, chunk)
	for range 1 << 20 {
		n, err := p.ReadBytes(buf)
		out = append(out, buf[:n]...)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("read: %v", err)
		}
	}
	t.Fatal("source never reached EOF")
	return nil
}

// splitPages parses a served byte stream into pages and fails on anything
// that is not a sequence of whole, checksum-valid pages.
func splitPages(t *testing.T, b []byte) []oggPageInfo {
	t.Helper()
	var pages []oggPageInfo
	for off := 0; off < len(b); {
		pg, ok := parseOggPage(b[off:])
		if !ok {
			t.Fatalf("served stream is not whole pages at byte %d", off)
		}
		pg.off = int64(off)
		pages = append(pages, pg)
		off += pg.length
	}
	return pages
}

// granuleJump returns the index of the first page whose granule does not
// follow on from the one before (a jump), or -1.
func granuleJump(pages []oggPageInfo) int {
	step := int64(seekTestRate * seekTestPageMs / 1000)
	for i := 1; i < len(pages); i++ {
		if pages[i-1].granule > 0 && pages[i].granule != pages[i-1].granule+step {
			return i
		}
	}
	return -1
}

func TestPassthroughSeekForwardMidPageFinishesThePageThenJumps(t *testing.T) {
	tr := buildSeekTestTrack(800) // 200 s
	p := newPassthroughSource(bytes.NewReader(tr.data), int64(len(tr.data)), tr.durationMs())

	// Serve a stretch that ends inside a page, as the pipe's 16 KB reads do.
	first := make([]byte, int(tr.pageOffs[20])+333)
	if _, err := io.ReadFull(passthroughReader{p}, first); err != nil {
		t.Fatal(err)
	}
	if err := p.SetPositionMs(120_000); err != nil {
		t.Fatalf("seek: %v", err)
	}
	if got := p.PositionMs(); got < 119_000 || got > 121_000 {
		t.Fatalf("position right after the seek = %dms, want about 120000", got)
	}

	out := append(first, readAllPassthrough(t, p, 16*1024)...)
	pages := splitPages(t, out)
	j := granuleJump(pages)
	if j < 0 {
		t.Fatal("no jump in the served stream")
	}
	if pages[j-1].off+int64(pages[j-1].length) <= int64(len(first)) {
		t.Fatalf("the jump came before the page that was being served was finished")
	}
	gotMs := pages[j].granule * 1000 / seekTestRate
	if gotMs < 119_000 || gotMs > 121_500 {
		t.Fatalf("landed at %dms, want about 120000", gotMs)
	}
	headers := 0
	for _, pg := range pages {
		if pg.granule == 0 {
			headers++
		}
	}
	if headers != 3 {
		t.Fatalf("header pages served %d times, want exactly the 3 of them once", headers)
	}
}

func TestPassthroughSeekBackwardJumpsBack(t *testing.T) {
	tr := buildSeekTestTrack(800)
	p := newPassthroughSource(bytes.NewReader(tr.data), int64(len(tr.data)), tr.durationMs())
	if _, err := io.CopyN(io.Discard, passthroughReader{p}, tr.pageOffs[600]+10); err != nil {
		t.Fatal(err)
	}
	if err := p.SetPositionMs(30_000); err != nil {
		t.Fatalf("seek: %v", err)
	}
	rest := readAllPassthrough(t, p, 4096)
	tail := tr.pageOffs[601] - tr.pageOffs[600] - 10
	if !bytes.Equal(rest[:tail], tr.data[tr.pageOffs[600]+10:tr.pageOffs[601]]) {
		t.Fatal("the page in flight was not finished first")
	}
	pages := splitPages(t, rest[tail:])
	gotMs := pages[0].granule * 1000 / seekTestRate
	if gotMs < 29_000 || gotMs > 31_500 {
		t.Fatalf("landed at %dms, want about 30000", gotMs)
	}
	if got := p.PositionMs(); got < tr.durationMs()-1000 {
		t.Fatalf("position at the end = %dms, want the track length %dms", got, tr.durationMs())
	}
}

// A start position given at load time (a Connect transfer, an episode's resume
// point) is set before a single byte went out: the header pages must still be
// served, once and whole, before the stream continues at the position.
func TestPassthroughSeekBeforeTheHeadersAreOut(t *testing.T) {
	tr := buildSeekTestTrack(400)
	p := newPassthroughSource(bytes.NewReader(tr.data), int64(len(tr.data)), tr.durationMs())
	if err := p.SetPositionMs(50_000); err != nil {
		t.Fatalf("seek: %v", err)
	}
	pages := splitPages(t, readAllPassthrough(t, p, 16*1024))
	if pages[0].flags&0x02 == 0 || pages[1].granule != 0 || pages[2].granule != 0 {
		t.Fatal("the stream does not open with the BOS and header pages")
	}
	gotMs := pages[3].granule * 1000 / seekTestRate
	if gotMs < 49_000 || gotMs > 51_500 {
		t.Fatalf("first audio page at %dms, want about 50000", gotMs)
	}
}

func TestPassthroughSeekPastTheEndLandsOnALatePage(t *testing.T) {
	tr := buildSeekTestTrack(200) // 50 s
	p := newPassthroughSource(bytes.NewReader(tr.data), int64(len(tr.data)), tr.durationMs())
	if _, err := io.CopyN(io.Discard, passthroughReader{p}, tr.pageOffs[10]); err != nil {
		t.Fatal(err)
	}
	if err := p.SetPositionMs(tr.durationMs() + 5000); err != nil {
		t.Fatalf("seek past the end: %v", err)
	}
	if got := p.PositionMs(); got < tr.durationMs()-2000 {
		t.Fatalf("position = %dms, want near the end %dms", got, tr.durationMs())
	}
	splitPages(t, readAllPassthrough(t, p, 16*1024))
}

// A restart still serves the stream from its first byte, BOS included: the
// consumer sees a new track start, as before.
func TestPassthroughSeekZeroAfterAJumpRestartsWithHeaders(t *testing.T) {
	tr := buildSeekTestTrack(200)
	p := newPassthroughSource(bytes.NewReader(tr.data), int64(len(tr.data)), tr.durationMs())
	if _, err := io.CopyN(io.Discard, passthroughReader{p}, tr.pageOffs[100]); err != nil {
		t.Fatal(err)
	}
	if err := p.SetPositionMs(40_000); err != nil {
		t.Fatal(err)
	}
	if err := p.SetPositionMs(0); err != nil {
		t.Fatal(err)
	}
	out := readAllPassthrough(t, p, 16*1024)
	if !bytes.Equal(out, tr.data) {
		t.Fatal("a restart after a pending jump did not serve the track from its first byte")
	}
}

func TestOggPageCRC(t *testing.T) {
	// The Ogg checksum is CRC-32/CKSUM without the final inversion; its check
	// value over "123456789" is 0x765e7680, so the raw register is 0x89a1897f.
	if got := oggPageCRC([]byte("123456789")); got != 0x89a1897f {
		t.Fatalf("crc(123456789) = %#08x, want 0x89a1897f", got)
	}
	// A built page verifies, and a flipped body byte is rejected.
	pg := seekTestPage(0, 1234, 9, []byte("hello ogg"))
	if _, ok := parseOggPage(pg); !ok {
		t.Fatal("a freshly built page does not verify")
	}
	pg[len(pg)-1] ^= 1
	if _, ok := parseOggPage(pg); ok {
		t.Fatal("a corrupted page verified")
	}
}
