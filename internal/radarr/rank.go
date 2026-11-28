package radarr

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Release is one indexer result, read the way the Marquee app reads a source
// (Rank.kt): resolution, picture, sound, kind and size, then a score.
type Release struct {
	GUID      string `json:"guid"`
	IndexerID int    `json:"indexerId"`
	Indexer   string `json:"indexer"`
	Protocol  string `json:"protocol"`
	Title     string `json:"title"`
	Size      int64  `json:"size"`
	SizeLabel string `json:"sizeLabel"`
	Seeders   int    `json:"seeders"`
	AgeDays   int    `json:"ageDays"`

	Res     int    `json:"res"`
	Picture string `json:"picture"` // DV | HDR10+ | HDR10 | HDR | SDR
	Audio   string `json:"audio"`   // "TrueHD Atmos", "DD+", "DTS-HD", ...
	Kind    string `json:"kind"`    // Remux | BluRay | WEB | HDTV | CAM | ""
	Group   string `json:"group"`
	Edition string `json:"edition,omitempty"`
	DTS     bool   `json:"dts"` // the soundbar cannot play it
	Disc    bool   `json:"-"`
	Lesser  bool   `json:"lesser,omitempty"` // upscaled, 3D, high frame rate
	Best    bool   `json:"best"`

	score float64
}

func re(s string) *regexp.Regexp { return regexp.MustCompile(`(?i)` + s) }

var (
	r2160 = re(`\b2160p\b`)
	// 4K/UHD names the source, not the encode: "UHD.BluRay.1080p" is 1080p.
	r4k      = re(`\b(?:4k|uhd)\b`)
	r1440    = re(`\b1440p\b`)
	r1080    = re(`\b(?:1080p|fhd)\b`)
	r720     = re(`\b720p\b`)
	rSD      = re(`\b(?:576p|480p|360p|sd|dvdrip|xvid)\b`)
	rRemux   = re(`\bremux\b`)
	rBluRay  = re(`\b(?:blu-?ray|bdrip|brrip|bdremux|bd25|bd50)\b`)
	rWeb     = re(`\bweb[ .-]?(?:dl|rip)?\b`)
	rHDTV    = re(`\bhdtv\b`)
	rCam     = re(`\b(?:cam|hdcam|camrip|telesync|hdts|ts|tc)\b`)
	rDV      = re(`\b(?:dv|dovi|dolby[ .-]?vision)\b`)
	rP8      = re(`\b(?:p8|dv ?8|profile ?8)\b`)
	rHDRp    = re(`\bhdr10\+|\bhdr10plus\b`)
	rHDR10   = re(`\bhdr10\b`)
	rHDR     = re(`\bhdr(?:10\+?)?\b`)
	rAtmos   = re(`\batmos\b`)
	rTrueHD  = re(`\btrue[ .-]?hd`)
	rDDP     = re(`\b(?:ddp|dd\+|e-?ac-?3|dolby[ .-]?digital[ .-]?plus)`)
	rDTSHD   = re(`\bdts[ .-]?(?:hd|ma|x)`)
	rDTS     = re(`\bdts\b`)
	rDD      = re(`\b(?:dd|ac-?3|dolby[ .-]?digital)[ .]?(?:[257]\.[01])?\b`)
	rFLAC    = re(`\bflac\b`)
	rAAC     = re(`\b(?:aac|opus)\b`)
	rLesser  = re(`\b(?:ai[ ._-]?upscal\w*|upscal\w*|\d{2,3}fps|hfr|3d|h?sbs)\b`)
	rDisc    = re(`\.(m2ts|iso)\b|\bBDMV\b|\bCOMPLETE[ ._-]?(UHD[ ._-]?)?BLU-?RAY\b|\bBD(25|50|66|100)\b|\bDISC\b|\bFULL[ ._-]?DISC\b`)
	rGroup   = regexp.MustCompile(`(?i)-([A-Za-z0-9]{2,15})(?:\[[^\]]*])?(?:\.(?:mkv|mp4|avi|ts|m2ts))?\s*$`)
	rExt     = re(`\bextended\b`)
	rDC      = re(`\bdirector'?s?[ .-]?cut\b`)
	rUnrated = re(`\bunrated\b`)
	notGroup = map[string]bool{"DL": true, "HD": true, "RIP": true, "WEB": true, "X264": true, "X265": true, "H264": true, "H265": true, "HEVC": true, "AVC": true, "DTS": true, "MA": true, "DDP": true, "AAC": true, "AC3": true, "ATMOS": true, "HDR": true, "DV": true, "SDR": true, "UHD": true, "4K": true, "2160P": true, "1080P": true, "720P": true}
)

func parse(title string, size int64) Release {
	t := strings.NewReplacer(".", " ", "_", " ").Replace(title)
	has := func(r *regexp.Regexp) bool { return r.MatchString(t) || r.MatchString(title) }
	rel := Release{Title: title, Size: size, Disc: rDisc.MatchString(title)}
	switch {
	case has(r2160):
		rel.Res = 2160
	case has(r1440):
		rel.Res = 1440
	case has(r1080):
		rel.Res = 1080
	case has(r720):
		rel.Res = 720
	case has(r4k):
		rel.Res = 2160
	case has(rSD):
		rel.Res = 480
	}
	switch {
	case has(rRemux):
		rel.Kind = "Remux"
	case has(rBluRay):
		rel.Kind = "BluRay"
	case has(rWeb):
		rel.Kind = "WEB"
	case has(rHDTV):
		rel.Kind = "HDTV"
	case has(rCam):
		rel.Kind = "CAM"
	}
	dv := has(rDV)
	// Blu-ray Dolby Vision is profile 7: the TV plays its HDR10 picture
	dv7 := dv && (rel.Kind == "Remux" || rel.Kind == "BluRay") && !has(rP8)
	picture := 0
	switch {
	case dv && !dv7:
		rel.Picture, picture = "DV", 4
	case dv7:
		rel.Picture, picture = "HDR10", 2
	case has(rHDRp):
		rel.Picture, picture = "HDR10+", 3
	case has(rHDR10):
		rel.Picture, picture = "HDR10", 2
	case has(rHDR):
		rel.Picture, picture = "HDR", 1
	default:
		rel.Picture = "SDR"
	}
	atmos := has(rAtmos)
	switch {
	case has(rTrueHD):
		rel.Audio = "TrueHD"
	case has(rDDP):
		rel.Audio = "DD+"
	case has(rDTSHD):
		rel.Audio = "DTS-HD"
	case has(rDTS):
		rel.Audio = "DTS"
	case has(rDD):
		rel.Audio = "DD"
	case has(rFLAC):
		rel.Audio = "FLAC"
	case has(rAAC):
		rel.Audio = "AAC"
	case atmos:
		rel.Audio = "DD+"
	}
	if atmos && rel.Audio != "" {
		rel.Audio += " Atmos"
	}
	rel.DTS = strings.HasPrefix(rel.Audio, "DTS")
	rel.Lesser = has(rLesser)
	switch {
	case has(rExt):
		rel.Edition = "EXTENDED"
	case has(rDC):
		rel.Edition = "DIRECTOR'S CUT"
	case has(rUnrated):
		rel.Edition = "UNRATED"
	}
	if m := rGroup.FindStringSubmatch(strings.TrimSpace(title)); m != nil && !notGroup[strings.ToUpper(m[1])] {
		rel.Group = m[1]
	}
	if size >= 1e9 {
		rel.SizeLabel = fmt.Sprintf("%.1f GB", float64(size)/1e9)
	} else if size > 0 {
		rel.SizeLabel = fmt.Sprintf("%.0f MB", float64(size)/1e6)
	}

	resTier := 0
	switch {
	case rel.Res >= 2160:
		resTier = 4
	case rel.Res >= 1440:
		resTier = 3
	case rel.Res >= 1080:
		resTier = 2
	case rel.Res >= 720:
		resTier = 1
	}
	// Bikram's order: resolution > DV/HDR > Atmos/TrueHD > ... > DTS last, then bigger
	sound := map[string]int{"TrueHD Atmos": 9, "DD+ Atmos": 8, "TrueHD": 7, "DD+": 6, "DD": 5, "FLAC": 4, "AAC": 3, "": 2}[rel.Audio]
	if rel.DTS {
		sound = 0
	}
	kind := map[string]float64{"Remux": 4, "BluRay": 3, "WEB": 2, "HDTV": 1, "CAM": -50}[rel.Kind]
	gb := float64(size) / 1e9
	if gb > 999 {
		gb = 999
	}
	rel.score = float64(resTier)*1e7 + float64(picture)*1e6 + float64(sound)*1e4 + gb*10 + kind
	if rel.Lesser {
		rel.score -= 5e8
	}
	if rel.DTS {
		rel.score -= 1e9 // listed, but last
	}
	return rel
}

// rank sorts best first and marks the first one that is not DTS as Best.
func rank(list []Release) {
	sort.SliceStable(list, func(i, j int) bool { return list[i].score > list[j].score })
	for i := range list {
		if !list[i].DTS && !list[i].Lesser && list[i].Kind != "CAM" {
			list[i].Best = true
			return
		}
	}
}
