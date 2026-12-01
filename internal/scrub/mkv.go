package scrub

import (
	"errors"
	"fmt"
	"math"
	"sort"
)

// Matroska element IDs used here (with their length-marker bits, as they appear in the file).
const (
	idEBML        = 0x1A45DFA3
	idSegment     = 0x18538067
	idSeekHead    = 0x114D9B74
	idSeek        = 0x4DBB
	idSeekID      = 0x53AB
	idSeekPos     = 0x53AC
	idInfo        = 0x1549A966
	idTimecodeSc  = 0x2AD7B1
	idDuration    = 0x4489
	idTracks      = 0x1654AE6B
	idTrackEntry  = 0xAE
	idTrackNumber = 0xD7
	idTrackType   = 0x83
	idCodecID     = 0x86
	idVideo       = 0xE0
	idPixelWidth  = 0xB0
	idPixelHeight = 0xBA
	idColour      = 0x55B0
	idTransfer    = 0x55BA
	idCues        = 0x1C53BB6B
	idCuePoint    = 0xBB
	idCueTime     = 0xB3
	idCuePosition = 0xB7
	idCueTrack    = 0xF7
	idCueCluster  = 0xF1
	idCueRelPos   = 0xF0
	idCluster     = 0x1F43B675
	idTimecode    = 0xE7
	idSimpleBlock = 0xA3
	idBlockGroup  = 0xA0
)

// ErrNotMKV means the file is not a Matroska/WebM file the engine can index.
var ErrNotMKV = errors.New("not an MKV with Cues")

// readID reads an element ID (marker bits kept) at p.
func readID(b []byte, p int) (id uint32, next int, err error) {
	if p >= len(b) {
		return 0, 0, errShort
	}
	n := 1
	for n <= 4 && b[p]&(0x80>>(n-1)) == 0 {
		n++
	}
	if n > 4 || p+n > len(b) {
		return 0, 0, errShort
	}
	for i := 0; i < n; i++ {
		id = id<<8 | uint32(b[p+i])
	}
	return id, p + n, nil
}

// readSize reads an element size at p; unknown sizes come back as -1.
func readSize(b []byte, p int) (size int64, next int, err error) {
	if p >= len(b) {
		return 0, 0, errShort
	}
	n := 1
	for n <= 8 && b[p]&(0x80>>(n-1)) == 0 {
		n++
	}
	if n > 8 || p+n > len(b) {
		return 0, 0, errShort
	}
	v := uint64(b[p] & (0xFF >> n))
	all := v == uint64(0xFF>>n)
	for i := 1; i < n; i++ {
		v = v<<8 | uint64(b[p+i])
		all = all && b[p+i] == 0xFF
	}
	if all {
		return -1, p + n, nil
	}
	return int64(v), p + n, nil
}

var errShort = errors.New("truncated element")

// maxSpanS caps how long a file may claim to be (48 h).
const maxSpanS = 48 * 3600

type element struct {
	id        uint32
	start     int // where the ID begins
	data, end int // where the payload begins and ends
}

// children lists the elements in b[a:z]. An element of unknown size runs to z.
func children(b []byte, a, z int) ([]element, error) {
	var out []element
	for p := a; p < z; {
		id, q, err := readID(b, p)
		if err != nil {
			return out, err
		}
		s, q, err := readSize(b, q)
		if err != nil {
			return out, err
		}
		if q > z { // header runs past the parent
			return out, errShort
		}
		end := z
		if s >= 0 {
			end = q + int(s)
		}
		if end > z {
			end = z
		}
		out = append(out, element{id, p, q, end})
		p = end
	}
	return out, nil
}

func uintOf(b []byte, e element) uint64 {
	var v uint64
	for _, c := range b[e.data:e.end] {
		v = v<<8 | uint64(c)
	}
	return v
}

// payload returns where the payload of the single element in b starts.
func payload(b []byte) (int, error) {
	_, q, err := readID(b, 0)
	if err != nil {
		return 0, err
	}
	_, q, err = readSize(b, q)
	return q, err
}

// Cue is one video keyframe entry from the Cues.
type Cue struct {
	Sec     float64
	Cluster int64 // offset of the cluster from the Segment payload start
	Rel     int64 // offset of the block within the cluster payload, -1 when absent
	Pos     int64 // MP4: file offset of the keyframe sample
	Len     int64 // MP4: size of the keyframe sample
}

// Index is what the engine needs from a file's header.
type Index struct {
	Kind      string // "mkv" or "mp4"
	Size      int64
	Head      []byte // EBML header element, copied into the thin file
	SegData   int64  // file offset of the Segment payload
	Info      []byte
	Tracks    []byte
	Video     uint64
	Width     int
	Height    int
	HDR       bool   // PQ or HLG transfer: needs a tone map
	Codec     string // the video track's CodecID, "V_MPEGH/ISO/HEVC"; MP4: "hevc" or "h264"
	ParamSets []byte // MP4: the decoder config's parameter sets, Annex B
	NALLen    int    // MP4: bytes of each NAL unit's length prefix
	Cues      []Cue
	DurationS float64
}

// headLayout finds the Segment payload and SeekHead targets in the first bytes of the file.
func headLayout(head []byte) (ebmlEnd int, segData int, seek map[uint32]int64, err error) {
	id, q, err := readID(head, 0)
	if err != nil || id != idEBML {
		return 0, 0, nil, ErrNotMKV
	}
	s, q, err := readSize(head, q)
	if err != nil || s < 0 {
		return 0, 0, nil, ErrNotMKV
	}
	ebmlEnd = q + int(s)
	id, q, err = readID(head, ebmlEnd)
	if err != nil || id != idSegment {
		return 0, 0, nil, ErrNotMKV
	}
	_, segData, err = readSize(head, q)
	if err != nil {
		return 0, 0, nil, ErrNotMKV
	}
	seek = map[uint32]int64{}
	top, _ := children(head, segData, len(head)) // the read window ends mid-element; that is fine
	for _, e := range top {
		if e.id == idCluster {
			break
		}
		if e.id != idSeekHead || e.end > len(head) {
			continue
		}
		entries, _ := children(head, e.data, e.end)
		for _, s := range entries {
			if s.id != idSeek {
				continue
			}
			var kid uint32
			pos := int64(-1)
			fields, _ := children(head, s.data, s.end)
			for _, f := range fields {
				switch f.id {
				case idSeekID:
					kid, _, _ = readID(head, f.data)
				case idSeekPos:
					pos = int64(uintOf(head, f))
				}
			}
			if kid != 0 && pos >= 0 {
				if _, dup := seek[kid]; !dup {
					seek[kid] = int64(segData) + pos
				}
			}
		}
	}
	for _, need := range []uint32{idInfo, idTracks, idCues} {
		if _, ok := seek[need]; !ok {
			return 0, 0, nil, fmt.Errorf("%w: SeekHead has no %X", ErrNotMKV, need)
		}
	}
	return ebmlEnd, segData, seek, nil
}

// parseInfo returns the timecode scale (ns) and duration (s).
func parseInfo(info []byte) (scale uint64, durS float64, err error) {
	q, err := payload(info)
	if err != nil {
		return 0, 0, err
	}
	scale = 1000000
	var dur float64
	es, _ := children(info, q, len(info))
	for _, e := range es {
		switch e.id {
		case idTimecodeSc:
			scale = uintOf(info, e)
		case idDuration:
			dur = floatOf(info, e)
		}
	}
	return scale, dur * float64(scale) / 1e9, nil
}

func floatOf(b []byte, e element) float64 {
	v := uintOf(b, e)
	switch e.end - e.data {
	case 4:
		return float64(math.Float32frombits(uint32(v)))
	case 8:
		return math.Float64frombits(v)
	}
	return 0
}

// parseTracks finds the first video track.
func parseTracks(tr []byte, ix *Index) error {
	q, err := payload(tr)
	if err != nil {
		return err
	}
	entries, _ := children(tr, q, len(tr))
	for _, t := range entries {
		if t.id != idTrackEntry {
			continue
		}
		var num, kind uint64
		var w, h int
		var codec string
		hdr := false
		fields, _ := children(tr, t.data, t.end)
		for _, f := range fields {
			switch f.id {
			case idTrackNumber:
				num = uintOf(tr, f)
			case idTrackType:
				kind = uintOf(tr, f)
			case idCodecID:
				if f.end-f.data <= 64 {
					codec = string(tr[f.data:f.end])
				}
			case idVideo:
				vs, _ := children(tr, f.data, f.end)
				for _, v := range vs {
					switch v.id {
					case idPixelWidth:
						w = int(uintOf(tr, v))
					case idPixelHeight:
						h = int(uintOf(tr, v))
					case idColour:
						cs, _ := children(tr, v.data, v.end)
						for _, c := range cs {
							if c.id == idTransfer {
								if x := uintOf(tr, c); x == 16 || x == 18 {
									hdr = true
								}
							}
						}
					}
				}
			}
		}
		if kind == 1 {
			ix.Video, ix.Width, ix.Height, ix.HDR, ix.Codec = num, w, h, hdr, codec
			return nil
		}
	}
	return fmt.Errorf("%w: no video track", ErrNotMKV)
}

// parseCues keeps the video track's cue points, sorted by time.
func parseCues(cues []byte, scale uint64, video uint64) ([]Cue, error) {
	q, err := payload(cues)
	if err != nil {
		return nil, err
	}
	points, _ := children(cues, q, len(cues))
	var out []Cue
	for _, cp := range points {
		if cp.id != idCuePoint {
			continue
		}
		var t uint64
		hasT := false
		var hit *Cue
		fields, _ := children(cues, cp.data, cp.end)
		for _, f := range fields {
			switch f.id {
			case idCueTime:
				t, hasT = uintOf(cues, f), true
			case idCuePosition:
				var tr uint64
				cl, rel := int64(-1), int64(-1)
				gs, _ := children(cues, f.data, f.end)
				for _, g := range gs {
					switch g.id {
					case idCueTrack:
						tr = uintOf(cues, g)
					case idCueCluster:
						cl = int64(uintOf(cues, g))
					case idCueRelPos:
						rel = int64(uintOf(cues, g))
					}
				}
				if tr == video && cl >= 0 {
					hit = &Cue{Cluster: cl, Rel: rel}
				}
			}
		}
		if hasT && hit != nil {
			hit.Sec = float64(t) * float64(scale) / 1e9
			out = append(out, *hit)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: no video cues", ErrNotMKV)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Sec < out[j].Sec })
	return out, nil
}

// Spots maps picture i (at i*every seconds) to the cue at or before it.
// The end is the duration or the last cue, whichever is later, but never past the last
// cue + 60 s or 48 h, so a bogus Duration or TimecodeScale cannot make a huge list.
func (ix *Index) Spots(every float64) []int {
	if !(every > 0) {
		every = 10
	}
	last := ix.Cues[len(ix.Cues)-1].Sec
	end := ix.DurationS
	if math.IsNaN(end) || math.IsInf(end, 0) || end < last {
		end = last
	}
	end = math.Min(end, math.Min(last+60, maxSpanS))
	if !(end >= 0) {
		end = 0
	}
	n := int(end/every) + 1
	out := make([]int, n)
	j := 0
	for i := 0; i < n; i++ {
		t := float64(i) * every
		for j+1 < len(ix.Cues) && ix.Cues[j+1].Sec <= t {
			j++
		}
		out[i] = j
	}
	return out
}
