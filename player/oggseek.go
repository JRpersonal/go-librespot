package player

import (
	"encoding/binary"
	"errors"
	"io"
)

// Locating a position inside a raw Ogg/Vorbis stream for the passthrough
// backend. The passthrough source never decodes, so a seek cannot be served by
// the Vorbis decoder: it has to find a real Ogg page near the wanted time and
// continue the raw byte stream from there. A page is only trusted when its
// checksum is right and it belongs to the track's own logical stream, so a
// stray "OggS" inside compressed audio is never taken for a page start.

// oggCRCTable is the Ogg page checksum table: CRC-32, polynomial 0x04c11db7,
// unreflected, initial value 0 (RFC 3533).
var oggCRCTable = func() (t [256]uint32) {
	for i := range t {
		r := uint32(i) << 24
		for range 8 {
			if r&0x80000000 != 0 {
				r = r<<1 ^ 0x04c11db7
			} else {
				r <<= 1
			}
		}
		t[i] = r
	}
	return
}()

// oggPageCRC computes the checksum of a whole page with its CRC field taken as
// zero.
func oggPageCRC(page []byte) uint32 {
	var crc uint32
	for i, b := range page {
		if i >= 22 && i < 26 {
			b = 0
		}
		crc = crc<<8 ^ oggCRCTable[byte(crc>>24)^b]
	}
	return crc
}

// oggPageInfo describes one checksum-valid page found in the stream.
type oggPageInfo struct {
	off     int64 // offset of the capture pattern
	length  int   // total page length, header included
	granule int64 // absolute granule position, -1 when no packet ends here
	serial  uint32
	flags   byte
}

// parseOggPage validates the page that starts at b[0]. It reports ok=false
// when the bytes are not a complete, checksum-valid page.
func parseOggPage(b []byte) (oggPageInfo, bool) {
	if len(b) < oggHeaderFixedSize || string(b[:4]) != oggCapturePattern || b[4] != 0 {
		return oggPageInfo{}, false
	}
	segs := int(b[26])
	if len(b) < oggHeaderFixedSize+segs {
		return oggPageInfo{}, false
	}
	body := 0
	for _, v := range b[oggHeaderFixedSize : oggHeaderFixedSize+segs] {
		body += int(v)
	}
	total := oggHeaderFixedSize + segs + body
	if len(b) < total {
		return oggPageInfo{}, false
	}
	if binary.LittleEndian.Uint32(b[22:26]) != oggPageCRC(b[:total]) {
		return oggPageInfo{}, false
	}
	return oggPageInfo{
		length:  total,
		granule: int64(binary.LittleEndian.Uint64(b[6:14])),
		serial:  binary.LittleEndian.Uint32(b[14:18]),
		flags:   b[5],
	}, true
}

// errNoOggPage is returned when no usable page follows an offset.
var errNoOggPage = errors.New("no ogg page found")

// oggSeekWindow is how far past an offset a page is searched for. Two maximal
// pages always contain the start of a complete one.
const oggSeekWindow = 2 * maxOggPageSize

// findOggAudioPage returns the first checksum-valid page of the given logical
// stream at or after off whose granule is known (a page on which no packet
// ends carries -1 and cannot place the jump in time).
func findOggAudioPage(r io.ReaderAt, size, off int64, serial uint32) (oggPageInfo, error) {
	for off < size {
		n := min(int64(oggSeekWindow), size-off)
		buf := make([]byte, n)
		got, err := r.ReadAt(buf, off)
		if err != nil && !errors.Is(err, io.EOF) {
			return oggPageInfo{}, err
		}
		buf = buf[:got]
		next := int64(-1)
		for i := 0; i+4 <= len(buf); i++ {
			if buf[i] != 'O' || string(buf[i:i+4]) != oggCapturePattern {
				continue
			}
			pg, ok := parseOggPage(buf[i:])
			if !ok {
				if len(buf)-i < maxOggPageSize && int64(got) == n && off+n < size {
					// The page may be cut off by the window: read on from here.
					next = off + int64(i)
					break
				}
				continue
			}
			if pg.serial != serial || pg.granule <= 0 {
				i += pg.length - 1
				continue
			}
			pg.off = off + int64(i)
			return pg, nil
		}
		if next < 0 {
			// Nothing in this window: move on, keeping an overlap so a page
			// straddling the window end is seen whole next time.
			next = off + max(int64(got)-maxOggPageSize, 1)
		}
		if got == 0 || next <= off {
			break
		}
		off = next
	}
	return oggPageInfo{}, errNoOggPage
}

// oggStreamLayout is what a seek needs to know about a track's stream: its
// serial, where the audio begins (the first page after the three Vorbis header
// packets) and the sample rate that turns granules into time.
type oggStreamLayout struct {
	serial    uint32
	audioOff  int64
	audioGran int64
	rate      int64
}

// probeOggLayout walks the header pages from the start of the stream.
func probeOggLayout(r io.ReaderAt, size int64) (oggStreamLayout, error) {
	var lay oggStreamLayout
	off := int64(0)
	for page := 0; off < size && page < 64; page++ {
		n := min(int64(maxOggPageSize), size-off)
		buf := make([]byte, n)
		got, err := r.ReadAt(buf, off)
		if err != nil && !errors.Is(err, io.EOF) {
			return lay, err
		}
		pg, ok := parseOggPage(buf[:got])
		if !ok {
			return lay, errNoOggPage
		}
		if page == 0 {
			if pg.flags&0x02 == 0 {
				return lay, errors.New("stream does not start with a BOS page")
			}
			lay.serial = pg.serial
			// Vorbis identification header: packet type 1, "vorbis",
			// version (4), channels (1), sample rate (4, little endian).
			body := buf[oggHeaderFixedSize+int(buf[26]) : pg.length]
			if len(body) < 16 || body[0] != 1 || string(body[1:7]) != "vorbis" {
				return lay, errors.New("first page is not a Vorbis identification header")
			}
			lay.rate = int64(binary.LittleEndian.Uint32(body[12:16]))
			if lay.rate <= 0 {
				return lay, errors.New("invalid sample rate")
			}
		} else if pg.serial == lay.serial && pg.granule > 0 {
			// Header pages carry granule 0; the first page with a real
			// granule is audio.
			lay.audioOff, lay.audioGran = off, pg.granule
			return lay, nil
		}
		off += int64(pg.length)
	}
	return lay, errNoOggPage
}
