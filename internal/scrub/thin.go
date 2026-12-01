package scrub

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"net/url"
	"os"
)

const (
	blockStep = 512 << 10 // first read past the block start, then grow by this much
	blockCap  = 8 << 20   // give up on a keyframe block larger than this
)

// fetchKeyframe reads the cluster at cue c only as far as its first video keyframe block,
// and returns a thin cluster holding the cluster Timecode and that block.
// For an MP4 it returns the keyframe sample as Annex B (fetchSample).
func (f *Fetcher) fetchKeyframe(ctx context.Context, u *url.URL, ix *Index, c Cue) ([]byte, error) {
	if ix.Kind == "mp4" {
		return f.fetchSample(ctx, u, ix, c)
	}
	at := ix.SegData + c.Cluster
	if c.Cluster < 0 || at < 0 || at >= ix.Size || c.Rel > blockCap {
		return nil, fmt.Errorf("%w: cue position outside the file", ErrNotMKV)
	}
	rel := c.Rel
	if rel < 0 {
		rel = 0
	}
	want := rel + blockStep
	buf, err := f.Get(ctx, u, at, min64(ix.Size-1, at+want))
	if err != nil {
		return nil, err
	}
	_, q, err := readID(buf, 0)
	if err != nil {
		return nil, err
	}
	_, cdata, err := readSize(buf, q)
	if err != nil {
		return nil, err
	}
	var timecode []byte
	for p := cdata; p < len(buf); {
		id, q, err := readID(buf, p)
		if err != nil {
			break
		}
		s, q, err := readSize(buf, q)
		if err != nil || s < 0 {
			break
		}
		end := q + int(s)
		isBlock := id == idSimpleBlock || id == idBlockGroup
		match := (c.Rel >= 0 && p == cdata+int(c.Rel)) || (c.Rel < 0 && isBlock && blockTrack(buf, id, q) == ix.Video)
		switch {
		case id == idTimecode && end <= len(buf):
			timecode = append([]byte(nil), buf[p:end]...)
		case match:
			if int64(end-p) > blockCap {
				return nil, fmt.Errorf("keyframe block of %d bytes", end-p)
			}
			block := buf[p:min(end, len(buf))]
			if end > len(buf) {
				rest, err := f.Get(ctx, u, at+int64(len(buf)), at+int64(end)-1)
				if err != nil {
					return nil, err
				}
				block = append(append([]byte(nil), block...), rest...)
			}
			return thinCluster(timecode, block), nil
		}
		if end > len(buf) {
			// an element we skip runs past what we read: read on from its end
			more, err := f.Get(ctx, u, at+int64(end), min64(ix.Size-1, at+int64(end)+blockStep))
			if err != nil {
				return nil, err
			}
			if int64(end)+int64(len(more)) > rel+blockCap {
				break
			}
			pad := make([]byte, end-len(buf))
			buf = append(append(buf, pad...), more...)
		}
		p = end
	}
	return nil, fmt.Errorf("no keyframe block in cluster at %d", at)
}

// blockTrack reads the track number from a SimpleBlock payload, or a BlockGroup's Block.
func blockTrack(b []byte, id uint32, data int) uint64 {
	if id == idBlockGroup {
		cid, q, err := readID(b, data)
		if err != nil || cid != 0xA1 {
			return 0
		}
		if _, data, err = readSize(b, q); err != nil {
			return 0
		}
	}
	if data >= len(b) {
		return 0
	}
	n := 1
	for n <= 8 && b[data]&(0x80>>(n-1)) == 0 {
		n++
	}
	if data+n > len(b) {
		return 0
	}
	v := uint64(b[data] & (0xFF >> n))
	for i := 1; i < n; i++ {
		v = v<<8 | uint64(b[data+i])
	}
	return v
}

// thinCluster wraps the Timecode and one block in a Cluster with an 8-byte size.
func thinCluster(timecode, block []byte) []byte {
	body := len(timecode) + len(block)
	out := make([]byte, 0, 12+body)
	out = binary.BigEndian.AppendUint32(out, idCluster)
	sz := make([]byte, 8)
	binary.BigEndian.PutUint64(sz, uint64(body))
	sz[0] = 0x01 // 8-byte length marker
	out = append(out, sz...)
	out = append(out, timecode...)
	return append(out, block...)
}

// writeThin writes header + a Segment of unknown size + Info + Tracks + the clusters in order.
// For an MP4 the pieces are already Annex B, and the thin file is just them in order.
func writeThin(path string, ix *Index, clusters [][]byte) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	w := bufio.NewWriterSize(f, 1<<20)
	if ix.Kind != "mp4" {
		w.Write(ix.Head)
		w.Write([]byte{0x18, 0x53, 0x80, 0x67, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF})
		w.Write(ix.Info)
		w.Write(ix.Tracks)
	}
	for _, c := range clusters {
		w.Write(c)
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
