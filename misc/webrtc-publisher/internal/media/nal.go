// Package media handles the phone's HEVC NAL units, Annex B and skipped pictures
// that repeat a still screen (hevc.go, cabac.go).
package media

// HEVC NAL unit types.
const (
	NalIDRWRADL = 19
	NalIDRNLP   = 20
	NalCRA      = 21
	NalVPS      = 32
	NalSPS      = 33
	NalPPS      = 34
)

// NalType is an HEVC NAL unit's type.
func NalType(nal []byte) int { return int(nal[0]>>1) & 0x3f }

// IsKey says whether a NAL type starts a decodable picture.
func IsKey(t int) bool { return t == NalIDRWRADL || t == NalIDRNLP || t == NalCRA }

// AnnexB joins NAL units with start codes, the layout LiveKit's H.265 payloader reads.
func AnnexB(nals ...[]byte) []byte {
	var b []byte
	for _, nal := range nals {
		b = append(b, 0, 0, 0, 1)
		b = append(b, nal...)
	}
	return b
}
