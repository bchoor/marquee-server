// Package scrub makes scrub pictures (Roku BIF) for remote MKV and MP4 streams by random access:
// it reads the file's keyframe index (MKV Cues, MP4 moov), range-fetches only the keyframe
// nearest each spot, writes those as one thin file (MKV, or an Annex-B stream for MP4) and
// decodes it in a single ffmpeg run (VAAPI when the probe passed).
// A one-a-minute BIF comes first, then the full interval. Pictures are kept forever.
// Jellyfin trickplay and Emby BIF sources (jf-, em- keys) come in a later step.
package scrub
