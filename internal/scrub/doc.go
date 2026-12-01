// Package scrub keeps scrub pictures (Roku BIF) that clients made and hand in, and serves
// them back: by the file's key, or to another file of the same title and length.
// The server makes no pictures itself and never reads a film: a TV that plays a film makes
// its pictures and sends the finished set (PUT /scrub/{fileKey}.bif). Sets are kept forever.
// A library video (jf-, em- keys) is answered with the media server's own pictures.
package scrub
