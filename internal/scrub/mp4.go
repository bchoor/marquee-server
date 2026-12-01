package scrub

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
)

// MP4 (ISO BMFF, also MOV and M4V) support. The moov box lists every video sample with its
// file offset and size, and stss lists the keyframes, so a keyframe is one exact range read.
// The thin file for MP4 is an Annex-B elementary stream: per keyframe the parameter sets,
// the keyframe's NAL units and an end-of-sequence NAL, so each one decodes on its own.

// ErrUnsupported means the file is a container or codec the engine cannot index. Like
// ErrNotMKV, a retry cannot help, so the job fails at once.
var ErrUnsupported = errors.New("unsupported file")

const maxMoov = 64 << 20 // a 3 h film's moov is a few MB

// mp4Box is one box inside a buffer: payload b[data:end].
type mp4Box struct {
	typ       string
	data, end int
}

// mp4Boxes lists the boxes in b[a:z]. A box running past z ends the list.
func mp4Boxes(b []byte, a, z int) []mp4Box {
	var out []mp4Box
	for p := a; p+8 <= z; {
		size := int64(binary.BigEndian.Uint32(b[p:]))
		typ := string(b[p+4 : p+8])
		hdr := 8
		switch size {
		case 1:
			if p+16 > z {
				return out
			}
			size, hdr = int64(binary.BigEndian.Uint64(b[p+8:])), 16
		case 0:
			size = int64(z - p)
		}
		if size < int64(hdr) || int64(p)+size > int64(z) {
			return out
		}
		out = append(out, mp4Box{typ, p + hdr, p + int(size)})
		p += int(size)
	}
	return out
}

func mp4Find(b []byte, a, z int, typ string) (mp4Box, bool) {
	for _, x := range mp4Boxes(b, a, z) {
		if x.typ == typ {
			return x, true
		}
	}
	return mp4Box{}, false
}

// mp4Path walks nested boxes: mp4Path(b, box, "mdia", "minf", "stbl").
func mp4Path(b []byte, x mp4Box, path ...string) (mp4Box, bool) {
	for _, t := range path {
		var ok bool
		if x, ok = mp4Find(b, x.data, x.end, t); !ok {
			return x, false
		}
	}
	return x, true
}

// isMP4 reports whether the file starts with an ISO BMFF top-level box.
func isMP4(head []byte) bool {
	if len(head) < 8 {
		return false
	}
	switch string(head[4:8]) {
	case "ftyp", "moov", "free", "skip", "wide", "mdat", "pnot", "styp":
		return true
	}
	return false
}

// readMP4Index finds the moov box (at the start or after mdat at the end), reads it and
// builds the keyframe list of the first video track.
func (f *Fetcher) readMP4Index(ctx context.Context, u *url.URL, size int64, head []byte) (*Index, error) {
	var moov []byte
	frag := false
	for off, n := int64(0), 0; off+8 <= size && n < 64; n++ {
		var h []byte
		if off+16 <= int64(len(head)) {
			h = head[off : off+16]
		} else {
			var err error
			if h, err = f.Get(ctx, u, off, min64(size-1, off+15)); err != nil {
				return nil, err
			}
		}
		if len(h) < 8 {
			break
		}
		bs := int64(binary.BigEndian.Uint32(h))
		typ := string(h[4:8])
		hdr := int64(8)
		switch bs {
		case 1:
			if len(h) < 16 {
				return nil, fmt.Errorf("%w: MP4 box at %d is cut short", ErrUnsupported, off)
			}
			bs, hdr = int64(binary.BigEndian.Uint64(h[8:])), 16
		case 0:
			bs = size - off
		}
		if bs < hdr || off+bs > size {
			return nil, fmt.Errorf("%w: MP4 box %q at %d has a bad size", ErrUnsupported, typ, off)
		}
		switch typ {
		case "moov":
			if bs > maxMoov {
				return nil, fmt.Errorf("%w: MP4 moov of %d bytes", ErrUnsupported, bs)
			}
			if off+bs <= int64(len(head)) {
				moov = head[off : off+bs]
			} else {
				var err error
				if moov, err = f.Get(ctx, u, off, off+bs-1); err != nil {
					return nil, err
				}
			}
		case "moof", "sidx", "styp":
			frag = true
		}
		if moov != nil {
			break
		}
		off += bs
	}
	if moov == nil {
		return nil, fmt.Errorf("%w: MP4 without a moov box", ErrUnsupported)
	}
	ix, err := parseMoov(moov)
	if err != nil {
		return nil, err
	}
	if len(ix.Cues) == 0 {
		if frag || hasBox(moov, "mvex") {
			return nil, fmt.Errorf("%w: fragmented MP4 not supported", ErrUnsupported)
		}
		return nil, fmt.Errorf("%w: MP4 video track has no samples", ErrUnsupported)
	}
	ix.Size = size
	return ix, nil
}

func hasBox(moov []byte, typ string) bool {
	_, ok := mp4Find(moov, 8, len(moov), typ)
	return ok
}

// parseMoov reads the first video track of a moov box (the whole box, header included).
func parseMoov(moov []byte) (*Index, error) {
	top := mp4Boxes(moov, 0, len(moov))
	if len(top) != 1 || top[0].typ != "moov" {
		return nil, fmt.Errorf("%w: bad MP4 moov", ErrUnsupported)
	}
	b := moov
	var durS float64
	if mvhd, ok := mp4Find(b, top[0].data, top[0].end, "mvhd"); ok {
		durS = fullBoxDuration(b, mvhd)
	}
	for _, trak := range mp4Boxes(b, top[0].data, top[0].end) {
		if trak.typ != "trak" {
			continue
		}
		hdlr, ok := mp4Path(b, trak, "mdia", "hdlr")
		if !ok || hdlr.data+12 > hdlr.end || string(b[hdlr.data+8:hdlr.data+12]) != "vide" {
			continue
		}
		mdhd, ok := mp4Path(b, trak, "mdia", "mdhd")
		if !ok {
			return nil, fmt.Errorf("%w: MP4 video track has no mdhd", ErrUnsupported)
		}
		scale := fullBoxTimescale(b, mdhd)
		if scale == 0 {
			return nil, fmt.Errorf("%w: MP4 video timescale 0", ErrUnsupported)
		}
		stbl, ok := mp4Path(b, trak, "mdia", "minf", "stbl")
		if !ok {
			return nil, fmt.Errorf("%w: MP4 video track has no stbl", ErrUnsupported)
		}
		ix := &Index{Kind: "mp4", DurationS: durS}
		if d := fullBoxDuration(b, mdhd); d > 0 {
			ix.DurationS = d
		}
		if err := parseStsd(b, stbl, ix); err != nil {
			return nil, err
		}
		cues, err := mp4Keyframes(b, stbl, scale)
		if err != nil {
			return nil, err
		}
		ix.Cues = cues
		return ix, nil
	}
	return nil, fmt.Errorf("%w: MP4 has no video track", ErrUnsupported)
}

// fullBoxTimescale and fullBoxDuration read mvhd/mdhd (version 0 or 1).
func fullBoxTimescale(b []byte, x mp4Box) uint32 {
	p := x.data
	if p+4 > x.end {
		return 0
	}
	if b[p] == 1 {
		p += 4 + 16
	} else {
		p += 4 + 8
	}
	if p+4 > x.end {
		return 0
	}
	return binary.BigEndian.Uint32(b[p:])
}

func fullBoxDuration(b []byte, x mp4Box) float64 {
	scale := fullBoxTimescale(b, x)
	if scale == 0 {
		return 0
	}
	p := x.data
	var d uint64
	if b[p] == 1 {
		p += 4 + 16 + 4
		if p+8 > x.end {
			return 0
		}
		d = binary.BigEndian.Uint64(b[p:])
		if d == ^uint64(0) {
			return 0
		}
	} else {
		p += 4 + 8 + 4
		if p+4 > x.end {
			return 0
		}
		d = uint64(binary.BigEndian.Uint32(b[p:]))
		if d == 0xFFFFFFFF {
			return 0
		}
	}
	return float64(d) / float64(scale)
}

// parseStsd reads the first sample entry: codec, size, NAL length size, parameter sets, HDR.
func parseStsd(b []byte, stbl mp4Box, ix *Index) error {
	stsd, ok := mp4Find(b, stbl.data, stbl.end, "stsd")
	if !ok || stsd.data+8 > stsd.end {
		return fmt.Errorf("%w: MP4 video track has no stsd", ErrUnsupported)
	}
	entries := mp4Boxes(b, stsd.data+8, stsd.end)
	if len(entries) == 0 {
		return fmt.Errorf("%w: MP4 stsd is empty", ErrUnsupported)
	}
	e := entries[0]
	switch e.typ {
	case "avc1", "avc3":
		ix.Codec = "h264"
	case "hvc1", "hev1":
		ix.Codec = "hevc"
	case "dvh1", "dvhe":
		ix.Codec, ix.HDR = "hevc", true
	default:
		return fmt.Errorf("%w: MP4 video codec %q not supported", ErrUnsupported, e.typ)
	}
	const visual = 78 // VisualSampleEntry fields before its child boxes
	if e.data+visual > e.end {
		return fmt.Errorf("%w: MP4 sample entry cut short", ErrUnsupported)
	}
	ix.Width = int(binary.BigEndian.Uint16(b[e.data+24:]))
	ix.Height = int(binary.BigEndian.Uint16(b[e.data+26:]))
	for _, c := range mp4Boxes(b, e.data+visual, e.end) {
		cfg := b[c.data:c.end]
		switch c.typ {
		case "avcC":
			if ix.Codec == "h264" {
				if err := parseAvcC(cfg, ix); err != nil {
					return err
				}
			}
		case "hvcC":
			if ix.Codec == "hevc" {
				if err := parseHvcC(cfg, ix); err != nil {
					return err
				}
			}
		case "colr":
			// nclx (ISO) and nclc (QuickTime): type, primaries, transfer, matrix
			if len(cfg) >= 10 && (string(cfg[:4]) == "nclx" || string(cfg[:4]) == "nclc") {
				if t := binary.BigEndian.Uint16(cfg[6:]); t == 16 || t == 18 {
					ix.HDR = true
				}
			}
		case "dvcC", "dvvC", "dvwC":
			ix.HDR = true // Dolby Vision: PQ or HLG
		}
	}
	if ix.NALLen == 0 {
		return fmt.Errorf("%w: MP4 %s track has no decoder config", ErrUnsupported, ix.Codec)
	}
	return nil
}

var startCode = []byte{0, 0, 0, 1}

func parseAvcC(c []byte, ix *Index) error {
	bad := fmt.Errorf("%w: bad avcC", ErrUnsupported)
	if len(c) < 7 {
		return bad
	}
	ix.NALLen = int(c[4]&3) + 1
	p := 5
	for set := 0; set < 2; set++ { // SPS, then PPS
		if p >= len(c) {
			return bad
		}
		n := int(c[p])
		if set == 0 {
			n &= 0x1F
		}
		p++
		for i := 0; i < n; i++ {
			if p+2 > len(c) {
				return bad
			}
			l := int(binary.BigEndian.Uint16(c[p:]))
			p += 2
			if p+l > len(c) {
				return bad
			}
			ix.ParamSets = append(append(ix.ParamSets, startCode...), c[p:p+l]...)
			p += l
		}
	}
	return nil
}

func parseHvcC(c []byte, ix *Index) error {
	bad := fmt.Errorf("%w: bad hvcC", ErrUnsupported)
	if len(c) < 23 {
		return bad
	}
	ix.NALLen = int(c[21]&3) + 1
	arrays := int(c[22])
	p := 23
	for a := 0; a < arrays; a++ {
		if p+3 > len(c) {
			return bad
		}
		n := int(binary.BigEndian.Uint16(c[p+1:]))
		p += 3
		for i := 0; i < n; i++ {
			if p+2 > len(c) {
				return bad
			}
			l := int(binary.BigEndian.Uint16(c[p:]))
			p += 2
			if p+l > len(c) {
				return bad
			}
			ix.ParamSets = append(append(ix.ParamSets, startCode...), c[p:p+l]...)
			p += l
		}
	}
	return nil
}

// mp4Keyframes returns one Cue per sync sample, with its decode time, file offset and size.
func mp4Keyframes(b []byte, stbl mp4Box, scale uint32) ([]Cue, error) {
	box := func(t string) []byte {
		if x, ok := mp4Find(b, stbl.data, stbl.end, t); ok {
			return b[x.data:x.end]
		}
		return nil
	}
	bad := func(t string) error { return fmt.Errorf("%w: bad MP4 %s", ErrUnsupported, t) }

	// sample sizes
	stsz := box("stsz")
	if len(stsz) < 12 {
		return nil, bad("stsz")
	}
	fixed := binary.BigEndian.Uint32(stsz[4:])
	count := int(binary.BigEndian.Uint32(stsz[8:]))
	if count == 0 {
		return nil, nil
	}
	if count > 20_000_000 || (fixed == 0 && len(stsz) < 12+4*count) {
		return nil, bad("stsz")
	}
	sizeOf := func(i int) int64 {
		if fixed != 0 {
			return int64(fixed)
		}
		return int64(binary.BigEndian.Uint32(stsz[12+4*i:]))
	}

	// chunk offsets
	var chunks []int64
	if co := box("stco"); co != nil {
		if len(co) < 8 {
			return nil, bad("stco")
		}
		n := int(binary.BigEndian.Uint32(co[4:]))
		if len(co) < 8+4*n {
			return nil, bad("stco")
		}
		for i := 0; i < n; i++ {
			chunks = append(chunks, int64(binary.BigEndian.Uint32(co[8+4*i:])))
		}
	} else if co := box("co64"); co != nil {
		if len(co) < 8 {
			return nil, bad("co64")
		}
		n := int(binary.BigEndian.Uint32(co[4:]))
		if len(co) < 8+8*n {
			return nil, bad("co64")
		}
		for i := 0; i < n; i++ {
			chunks = append(chunks, int64(binary.BigEndian.Uint64(co[8+8*i:])))
		}
	} else {
		return nil, bad("chunk offsets")
	}

	// samples per chunk
	stsc := box("stsc")
	if len(stsc) < 8 {
		return nil, bad("stsc")
	}
	nsc := int(binary.BigEndian.Uint32(stsc[4:]))
	if nsc == 0 || len(stsc) < 8+12*nsc {
		return nil, bad("stsc")
	}

	// sample offsets, walking chunk by chunk
	offs := make([]int64, count)
	s := 0
	for e := 0; e < nsc && s < count; e++ {
		first := int(binary.BigEndian.Uint32(stsc[8+12*e:])) - 1
		per := int(binary.BigEndian.Uint32(stsc[12+12*e:]))
		last := len(chunks)
		if e+1 < nsc {
			last = int(binary.BigEndian.Uint32(stsc[8+12*(e+1):])) - 1
		}
		if first < 0 || last > len(chunks) || per <= 0 {
			return nil, bad("stsc")
		}
		for c := first; c < last && s < count; c++ {
			at := chunks[c]
			for k := 0; k < per && s < count; k++ {
				offs[s] = at
				at += sizeOf(s)
				s++
			}
		}
	}
	if s < count {
		return nil, bad("stsc")
	}

	// decode times
	stts := box("stts")
	if len(stts) < 8 {
		return nil, bad("stts")
	}
	nts := int(binary.BigEndian.Uint32(stts[4:]))
	if len(stts) < 8+8*nts {
		return nil, bad("stts")
	}
	times := make([]uint64, count)
	var t uint64
	s = 0
	for e := 0; e < nts && s < count; e++ {
		n := int(binary.BigEndian.Uint32(stts[8+8*e:]))
		d := uint64(binary.BigEndian.Uint32(stts[12+8*e:]))
		for k := 0; k < n && s < count; k++ {
			times[s] = t
			t += d
			s++
		}
	}

	// keyframes; no stss means every sample is one
	var sync []int
	if ss := box("stss"); ss != nil {
		if len(ss) < 8 {
			return nil, bad("stss")
		}
		n := int(binary.BigEndian.Uint32(ss[4:]))
		if len(ss) < 8+4*n {
			return nil, bad("stss")
		}
		for i := 0; i < n; i++ {
			if k := int(binary.BigEndian.Uint32(ss[8+4*i:])) - 1; k >= 0 && k < count {
				sync = append(sync, k)
			}
		}
	} else {
		for i := 0; i < count; i++ {
			sync = append(sync, i)
		}
	}
	out := make([]Cue, 0, len(sync))
	for _, k := range sync {
		out = append(out, Cue{Sec: float64(times[k]) / float64(scale), Cluster: -1, Rel: -1, Pos: offs[k], Len: sizeOf(k)})
	}
	return out, nil
}

// fetchSample reads one MP4 keyframe sample and returns it as Annex B: the parameter sets,
// the sample's NAL units and an end-of-sequence NAL, so the next keyframe starts afresh.
func (f *Fetcher) fetchSample(ctx context.Context, u *url.URL, ix *Index, c Cue) ([]byte, error) {
	if c.Len <= 0 || c.Len > blockCap || c.Pos < 0 || c.Pos+c.Len > ix.Size {
		return nil, fmt.Errorf("%w: MP4 sample of %d bytes at %d", ErrUnsupported, c.Len, c.Pos)
	}
	data, err := f.Get(ctx, u, c.Pos, c.Pos+c.Len-1)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(ix.ParamSets)+len(data)+64)
	out = append(out, ix.ParamSets...)
	for p := 0; p+ix.NALLen <= len(data); {
		var l int
		for i := 0; i < ix.NALLen; i++ {
			l = l<<8 | int(data[p+i])
		}
		p += ix.NALLen
		if l <= 0 || p+l > len(data) {
			break
		}
		out = append(append(out, startCode...), data[p:p+l]...)
		p += l
	}
	if ix.Codec == "hevc" {
		out = append(out, 0, 0, 0, 1, 0x48, 0x01) // EOS_NUT (36)
	} else {
		out = append(out, 0, 0, 0, 1, 0x0A) // end of sequence (10)
	}
	return out, nil
}
