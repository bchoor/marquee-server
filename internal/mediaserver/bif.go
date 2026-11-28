package mediaserver

import "encoding/binary"

// WriteBIF packs JPEG pictures into a standard BIF file (spec section 4.6):
// little-endian, picture i at time i x intervalMs. intervalMs is also the
// "ms per time unit" field, so a 10 s interval gives the usual 10000.
//
// This lives here because the first user is trickplay conversion. The scrub
// engine (step 3) writes BIF too and may take this function over; it has no
// dependency on the rest of the package.
func WriteBIF(frames [][]byte, intervalMs uint32) []byte {
	n := len(frames)
	head := 64 + 8*(n+1)
	total := head
	for _, f := range frames {
		total += len(f)
	}
	out := make([]byte, head, total)
	copy(out, []byte{0x89, 'B', 'I', 'F', 0x0D, 0x0A, 0x1A, 0x0A})
	le := binary.LittleEndian
	le.PutUint32(out[8:], 0)
	le.PutUint32(out[12:], uint32(n))
	le.PutUint32(out[16:], intervalMs)
	off := uint32(head)
	for i, f := range frames {
		le.PutUint32(out[64+8*i:], uint32(i))
		le.PutUint32(out[64+8*i+4:], off)
		off += uint32(len(f))
	}
	le.PutUint32(out[64+8*n:], 0xFFFFFFFF)
	le.PutUint32(out[64+8*n+4:], off)
	for _, f := range frames {
		out = append(out, f...)
	}
	return out
}

var bifMagic = []byte{0x89, 'B', 'I', 'F', 0x0D, 0x0A, 0x1A, 0x0A}

func isBIF(b []byte) bool {
	return len(b) >= 64 && string(b[:8]) == string(bifMagic)
}
