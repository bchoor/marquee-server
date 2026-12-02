package scrub

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image/jpeg"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"
)

// maxPutBytes caps a set of pictures a client hands in. A 4 h film at one 320 px picture
// every 10 s is about 30 MB.
const maxPutBytes = 64 << 20

// checkBIF reports the picture count, the ms per time unit and the first picture's width
// of a BIF (Roku's layout: a 64-byte header, one index entry per picture and an end marker,
// then the JPEGs), or an error saying what is wrong with it.
func checkBIF(b []byte) (count int, unitMs int64, width int, err error) {
	if len(b) < 72 || !bytes.Equal(b[:8], []byte{0x89, 'B', 'I', 'F', 0x0D, 0x0A, 0x1A, 0x0A}) {
		return 0, 0, 0, errors.New("not a BIF file")
	}
	n := int64(binary.LittleEndian.Uint32(b[12:]))
	unitMs = int64(binary.LittleEndian.Uint32(b[16:]))
	if unitMs == 0 {
		unitMs = 1000
	}
	first := 64 + 8*(n+1)
	if n < 1 || first > int64(len(b)) {
		return 0, 0, 0, errors.New("the picture count does not fit the file")
	}
	prev := first
	for i := int64(0); i <= n; i++ {
		at := 64 + 8*i
		t, off := binary.LittleEndian.Uint32(b[at:]), int64(binary.LittleEndian.Uint32(b[at+4:]))
		switch {
		case i < n && int64(t) != i:
			return 0, 0, 0, errors.New("the index is not one entry per picture")
		case i == n && t != 0xFFFFFFFF:
			return 0, 0, 0, errors.New("the index has no end marker")
		case i == 0 && off != first, off < prev, off > int64(len(b)), i == n && off != int64(len(b)):
			return 0, 0, 0, errors.New("the index does not fit the file")
		}
		prev = off
	}
	end := int64(binary.LittleEndian.Uint32(b[64+8+4:]))
	cfg, jerr := jpeg.DecodeConfig(bytes.NewReader(b[first:end]))
	if jerr != nil {
		return 0, 0, 0, errors.New("the first picture is not a JPEG")
	}
	return int(n), unitMs, cfg.Width, nil
}

// checkPartBIF reports the spot count and how many spots have a picture of a part set:
// Roku's layout like checkBIF, where a spot without a picture is an empty entry. At least
// one picture must be there and be a JPEG.
func checkPartBIF(b []byte) (count, pictures int, err error) {
	if len(b) < 72 || !bytes.Equal(b[:8], []byte{0x89, 'B', 'I', 'F', 0x0D, 0x0A, 0x1A, 0x0A}) {
		return 0, 0, errors.New("not a BIF file")
	}
	n := int64(binary.LittleEndian.Uint32(b[12:]))
	first := 64 + 8*(n+1)
	if n < 1 || first > int64(len(b)) {
		return 0, 0, errors.New("the picture count does not fit the file")
	}
	prev, firstPic := first, int64(-1)
	for i := int64(0); i <= n; i++ {
		at := 64 + 8*i
		t, off := binary.LittleEndian.Uint32(b[at:]), int64(binary.LittleEndian.Uint32(b[at+4:]))
		switch {
		case i < n && int64(t) != i:
			return 0, 0, errors.New("the index is not one entry per spot")
		case i == n && t != 0xFFFFFFFF:
			return 0, 0, errors.New("the index has no end marker")
		case i == 0 && off != first, off < prev, off > int64(len(b)), i == n && off != int64(len(b)):
			return 0, 0, errors.New("the index does not fit the file")
		}
		if i > 0 && off > prev {
			pictures++
			if firstPic < 0 {
				firstPic = prev
			}
		}
		prev = off
	}
	if firstPic < 0 {
		return 0, 0, errors.New("no pictures")
	}
	if _, jerr := jpeg.DecodeConfig(bytes.NewReader(b[firstPic:])); jerr != nil {
		return 0, 0, errors.New("the first picture is not a JPEG")
	}
	return int(n), pictures, nil
}

// ServePut answers PUT /scrub/{fileKey}.bif: a client that made a file's pictures itself
// hands the finished set in, so the next client gets it at once.
// ?title= and ?durationMs= are kept, so other files of the same title and length use it too.
// A file that already has its full set keeps it. The log names the key and sizes only.
func (s *Service) ServePut(w http.ResponseWriter, r *http.Request, key string) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPutBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "over " + strconv.Itoa(maxPutBytes>>20) + " MB"}, 0)
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the upload was cut off"}, 0)
		return
	}
	count, unitMs, width, err := checkBIF(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()}, 0)
		return
	}
	final := s.st.path(key, "index.bif")
	m, _ := s.st.readMeta(key)
	if exists(final) && m != nil && m.State == stDone {
		writeJSON(w, http.StatusOK, map[string]any{"state": stDone, "kept": true, "count": m.Count}, 0)
		return
	}
	q := r.URL.Query()
	now := time.Now().UTC()
	if m == nil {
		m = &Meta{Key: key, Created: now}
	}
	if t := q.Get("title"); titleRE.MatchString(t) {
		m.Title = t
	}
	if d, _ := strconv.ParseInt(q.Get("durationMs"), 10, 64); d > 0 {
		m.DurationMs = d
	}
	if err := os.MkdirAll(s.st.dir(key), 0o755); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot write data folder"}, 0)
		return
	}
	if err := writeAtomic(final, body, 0o644); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot write data folder"}, 0)
		return
	}
	m.Count, m.IntervalMs, m.Width, m.Engine = count, unitMs, width, Engine
	m.SourceHost, m.ReusedFrom = "client", ""
	m.State, m.Finished = stDone, now
	if err := s.st.writeMeta(m); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot write data folder"}, 0)
		return
	}
	s.addTitle(m)
	s.dropPart(key)
	s.log.Info("scrub handed in", "key", key, "pictures", count, "bytes", len(body))
	writeJSON(w, http.StatusOK, map[string]any{"state": stDone, "count": count}, 0)
}
