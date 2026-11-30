package media

// Repeat pictures for a still screen. The phone sends nothing at all while its screen stands still, and a browser that
// gets no frame for 3 s asks for a keyframe, which the phone cannot give then (it answers a FIR only with its next
// frame): so every viewer would make the publisher replay its whole GOP every ~3.5 s. The app repeats its last frame
// instead; the phone's stream cannot be repeated as is (a P-frame applied twice is a different picture), so the
// dongle writes its own: a P picture whose every coding unit is skipped (zero motion from the previous picture, no
// residual, no deblocking or SAO), on a PPS of its own without wavefronts, so one CABAC substream codes it.
//
// It references only the picture before it, so the phone's next frames, which reference the phone's own earlier
// pictures, cannot follow it: after a repeat the publisher drops the phone's frames until its next IDR (a FIR gets
// one with the next frame).

import (
	"errors"

	"github.com/livekit/mediatransportutil/pkg/codec"
)

// HEVC NAL unit types used here.
const (
	nalTrailR    = 1
	nalBLAWLP    = 16
	nalRSVIRAP23 = 23
)

// bitReader reads an RBSP, emulation prevention already removed.
type bitReader struct {
	b   []byte
	pos int
	err bool
}

func (r *bitReader) u(n int) uint32 {
	var v uint32
	for i := 0; i < n; i++ {
		if r.pos >= len(r.b)*8 {
			r.err = true
			return 0
		}
		v = v<<1 | uint32(r.b[r.pos/8]>>(7-r.pos%8))&1
		r.pos++
	}
	return v
}

func (r *bitReader) flag() bool { return r.u(1) == 1 }

func (r *bitReader) ue() uint32 {
	zeros := 0
	for r.u(1) == 0 {
		if r.err || zeros > 31 {
			r.err = true
			return 0
		}
		zeros++
	}
	return 1<<zeros - 1 + r.u(zeros)
}

func (r *bitReader) se() int32 {
	k := r.ue()
	if k&1 == 1 {
		return int32((k + 1) / 2)
	}
	return -int32(k / 2)
}

// bitWriter writes an RBSP.
type bitWriter struct {
	b []byte
	n int // bits written
}

func (w *bitWriter) u(v uint32, n int) {
	for i := n - 1; i >= 0; i-- {
		if w.n%8 == 0 {
			w.b = append(w.b, 0)
		}
		w.b[len(w.b)-1] |= byte((v>>i)&1) << (7 - w.n%8)
		w.n++
	}
}

func (w *bitWriter) flag(b bool) {
	if b {
		w.u(1, 1)
	} else {
		w.u(0, 1)
	}
}

func (w *bitWriter) ue(v uint32) {
	v++
	n := 0
	for x := v; x > 1; x >>= 1 {
		n++
	}
	w.u(0, n)
	w.u(v, n+1)
}

func (w *bitWriter) se(v int32) {
	if v > 0 {
		w.ue(uint32(2*v - 1))
	} else {
		w.ue(uint32(-2 * v))
	}
}

// alignZero pads with zero bits to the byte boundary; alignOne writes a 1 first (rbsp_trailing_bits, byte_alignment).
func (w *bitWriter) alignZero() {
	for w.n%8 != 0 {
		w.u(0, 1)
	}
}

func (w *bitWriter) alignOne() {
	w.u(1, 1)
	w.alignZero()
}

// unescape removes emulation prevention bytes from a NAL unit.
func unescape(nal []byte) []byte {
	out := make([]byte, 0, len(nal))
	zeros := 0
	for _, c := range nal {
		if zeros >= 2 && c == 3 {
			zeros = 0
			continue
		}
		out = append(out, c)
		if c == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

// escape adds emulation prevention bytes.
func escape(rbsp []byte) []byte {
	out := make([]byte, 0, len(rbsp)+len(rbsp)/64)
	zeros := 0
	for _, c := range rbsp {
		if zeros >= 2 && c <= 3 {
			out = append(out, 3)
			zeros = 0
		}
		out = append(out, c)
		if c == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

// sps holds what writing a skipped picture and reading a slice's POC need.
type sps struct {
	id                 uint32
	chromaArrayType    uint32
	separateColour     bool
	width, height      int
	pocBits            int
	minCbLog2, ctbLog2 int
	sao                bool
	numShortTermRPS    uint32
	longTerm           bool
	numLongTermSPS     uint32
	tmvp               bool
}

// pps holds what reading a slice's POC needs.
type pps struct {
	id, spsID          uint32
	outputFlagPresent  bool
	numExtraHeaderBits int
}

var errSyntax = errors.New("hevc: truncated or unsupported parameter set")

func Dimensions(nal []byte) (int, int, error) {
	if len(nal) < 3 || NalType(nal) != NalSPS {
		return 0, 0, errSyntax
	}
	size := codec.ExtractH265VideoSize(nal)
	if size.Width == 0 || size.Height == 0 || size.Width > 65535 || size.Height > 65535 {
		return 0, 0, errSyntax
	}
	return int(size.Width), int(size.Height), nil
}

func parseSPS(nal []byte) (*sps, error) {
	if len(nal) < 3 || int(nal[0]>>1)&0x3f != NalSPS {
		return nil, errSyntax
	}
	r := &bitReader{b: unescape(nal[2:])}
	s := &sps{}
	r.u(4) // sps_video_parameter_set_id
	maxSubLayersMinus1 := int(r.u(3))
	r.u(1) // sps_temporal_id_nesting_flag
	profileTierLevel(r, maxSubLayersMinus1)
	s.id = r.ue()
	chroma := r.ue()
	if chroma == 3 {
		s.separateColour = r.flag()
	}
	s.chromaArrayType = chroma
	if s.separateColour {
		s.chromaArrayType = 0
	}
	s.width, s.height = int(r.ue()), int(r.ue())
	if r.flag() { // conformance_window_flag
		r.ue()
		r.ue()
		r.ue()
		r.ue()
	}
	r.ue() // bit_depth_luma_minus8
	r.ue() // bit_depth_chroma_minus8
	s.pocBits = int(r.ue()) + 4
	from := maxSubLayersMinus1
	if r.flag() { // sps_sub_layer_ordering_info_present_flag
		from = 0
	}
	for i := from; i <= maxSubLayersMinus1; i++ {
		r.ue()
		r.ue()
		r.ue()
	}
	s.minCbLog2 = int(r.ue()) + 3
	s.ctbLog2 = s.minCbLog2 + int(r.ue())
	r.ue()                    // log2_min_luma_transform_block_size_minus2
	r.ue()                    // log2_diff_max_min_luma_transform_block_size
	r.ue()                    // max_transform_hierarchy_depth_inter
	r.ue()                    // max_transform_hierarchy_depth_intra
	if r.flag() && r.flag() { // scaling_list_enabled_flag, sps_scaling_list_data_present_flag
		scalingListData(r)
	}
	r.u(1) // amp_enabled_flag
	s.sao = r.flag()
	if r.flag() { // pcm_enabled_flag
		r.u(4)
		r.u(4)
		r.ue()
		r.ue()
		r.u(1)
	}
	s.numShortTermRPS = r.ue()
	if s.numShortTermRPS > 64 {
		return nil, errSyntax
	}
	numDeltaPocs := make([]int, s.numShortTermRPS)
	for i := range numDeltaPocs {
		numDeltaPocs[i] = shortTermRPS(r, i, numDeltaPocs)
	}
	if s.longTerm = r.flag(); s.longTerm {
		s.numLongTermSPS = r.ue()
		for i := uint32(0); i < s.numLongTermSPS; i++ {
			r.u(s.pocBits)
			r.u(1)
		}
	}
	s.tmvp = r.flag()
	if r.err || s.width <= 0 || s.height <= 0 || s.ctbLog2 < 4 || s.ctbLog2 > 6 {
		return nil, errSyntax
	}
	return s, nil
}

func profileTierLevel(r *bitReader, maxSubLayersMinus1 int) {
	r.u(32)
	r.u(32)
	r.u(32) // general profile, flags and level: 96 bits
	profile := make([]bool, maxSubLayersMinus1)
	level := make([]bool, maxSubLayersMinus1)
	for i := 0; i < maxSubLayersMinus1; i++ {
		profile[i], level[i] = r.flag(), r.flag()
	}
	if maxSubLayersMinus1 > 0 {
		for i := maxSubLayersMinus1; i < 8; i++ {
			r.u(2)
		}
	}
	for i := 0; i < maxSubLayersMinus1; i++ {
		if profile[i] {
			r.u(32)
			r.u(32)
			r.u(24)
		}
		if level[i] {
			r.u(8)
		}
	}
}

func scalingListData(r *bitReader) {
	for sizeID := 0; sizeID < 4; sizeID++ {
		step := 1
		if sizeID == 3 {
			step = 3
		}
		for matrixID := 0; matrixID < 6; matrixID += step {
			if !r.flag() { // scaling_list_pred_mode_flag
				r.ue()
				continue
			}
			coefs := min(64, 1<<(4+sizeID<<1))
			if sizeID > 1 {
				r.se()
			}
			for i := 0; i < coefs; i++ {
				r.se()
			}
		}
	}
}

// shortTermRPS reads st_ref_pic_set(idx) of an SPS and returns its NumDeltaPocs.
func shortTermRPS(r *bitReader, idx int, numDeltaPocs []int) int {
	if idx != 0 && r.flag() { // inter_ref_pic_set_prediction_flag
		r.u(1)         // delta_rps_sign
		r.ue()         // abs_delta_rps_minus1
		ref := idx - 1 // delta_idx_minus1 is only in slice headers
		n := 0
		for j := 0; j <= numDeltaPocs[ref]; j++ {
			used := r.flag()
			useDelta := true
			if !used {
				useDelta = r.flag()
			}
			if useDelta {
				n++
			}
		}
		return n
	}
	neg, pos := int(r.ue()), int(r.ue())
	if neg > 16 || pos > 16 {
		r.err = true
		return 0
	}
	for i := 0; i < neg+pos; i++ {
		r.ue()
		r.u(1)
	}
	return neg + pos
}

func parsePPS(nal []byte) (*pps, error) {
	if len(nal) < 3 || int(nal[0]>>1)&0x3f != NalPPS {
		return nil, errSyntax
	}
	r := &bitReader{b: unescape(nal[2:])}
	p := &pps{id: r.ue(), spsID: r.ue()}
	r.u(1) // dependent_slice_segments_enabled_flag
	p.outputFlagPresent = r.flag()
	p.numExtraHeaderBits = int(r.u(3))
	if r.err || p.id > 63 {
		return nil, errSyntax
	}
	return p, nil
}

// Repeater writes skipped pictures for one SPS and PPS of the phone's.
type Repeater struct {
	sps    *sps
	pps    *pps
	ppsID  uint32
	ourPPS []byte // NAL unit
	data   []byte // the slice data of a skipped picture, the same for every one
}

// NewRepeater prepares skipped pictures for the phone's SPS and PPS (whole NAL units, no start code).
func NewRepeater(spsNAL, ppsNAL []byte) (*Repeater, error) {
	s, err := parseSPS(spsNAL)
	if err != nil {
		return nil, err
	}
	p, err := parsePPS(ppsNAL)
	if err != nil {
		return nil, err
	}
	rp := &Repeater{sps: s, pps: p, ppsID: (p.id + 1) % 64}
	rp.ourPPS = rp.writePPS()
	rp.data = rp.skipData()
	return rp, nil
}

// POC returns a slice's slice_pic_order_cnt_lsb (0 for an IDR), if the NAL unit is the first slice of a picture.
func (rp *Repeater) POC(nal []byte) (int, bool) {
	if len(nal) < 3 {
		return 0, false
	}
	typ := int(nal[0]>>1) & 0x3f
	if typ > nalRSVIRAP23 || (typ > 9 && typ < nalBLAWLP) {
		return 0, false // not a slice of a coded picture
	}
	head := nal[2:min(len(nal), 64)]
	r := &bitReader{b: unescape(head)}
	if !r.flag() { // first_slice_segment_in_pic_flag
		return 0, false
	}
	if typ >= nalBLAWLP {
		r.u(1) // no_output_of_prior_pics_flag
	}
	if r.ue() != rp.pps.id {
		return 0, false
	}
	r.u(rp.pps.numExtraHeaderBits)
	r.ue() // slice_type
	if rp.pps.outputFlagPresent {
		r.u(1)
	}
	if rp.sps.separateColour {
		r.u(2)
	}
	if typ == NalIDRWRADL || typ == NalIDRNLP {
		return 0, !r.err
	}
	poc := int(r.u(rp.sps.pocBits))
	return poc, !r.err
}

// Picture returns the NAL units of a skipped picture with POC lsb poc (taken modulo the SPS's range): our PPS and
// the slice.
func (rp *Repeater) Picture(poc int) [][]byte {
	s := rp.sps
	w := &bitWriter{}
	w.u(nalTrailR<<9|1, 16) // NAL header: TRAIL_R, layer 0, TemporalId 0
	w.flag(true)            // first_slice_segment_in_pic_flag
	w.ue(rp.ppsID)
	w.ue(1) // slice_type P
	if s.separateColour {
		w.u(0, 2)
	}
	w.u(uint32(poc)&(1<<s.pocBits-1), s.pocBits)
	w.flag(false) // short_term_ref_pic_set_sps_flag: our own set, the previous picture only
	if s.numShortTermRPS != 0 {
		w.flag(false) // inter_ref_pic_set_prediction_flag
	}
	w.ue(1)      // num_negative_pics
	w.ue(0)      // num_positive_pics
	w.ue(0)      // delta_poc_s0_minus1
	w.flag(true) // used_by_curr_pic_s0_flag
	if s.longTerm {
		if s.numLongTermSPS > 0 {
			w.ue(0) // num_long_term_sps
		}
		w.ue(0) // num_long_term_pics
	}
	if s.tmvp {
		w.flag(false) // slice_temporal_mvp_enabled_flag
	}
	if s.sao {
		w.flag(false) // slice_sao_luma_flag
		if s.chromaArrayType != 0 {
			w.flag(false) // slice_sao_chroma_flag
		}
	}
	w.flag(false) // num_ref_idx_active_override_flag: one reference, as our PPS says
	w.ue(4)       // five_minus_max_num_merge_cand: one candidate, so no merge_idx
	w.se(0)       // slice_qp_delta
	w.alignOne()  // byte_alignment()
	rbsp := append(w.b, rp.data...)
	return [][]byte{rp.ourPPS, escape(rbsp)}
}

// writePPS writes our PPS: the phone's SPS, one reference, no wavefronts, tiles, deblocking or QP deltas.
func (rp *Repeater) writePPS() []byte {
	w := &bitWriter{}
	w.u(NalPPS<<9|1, 16)
	w.ue(rp.ppsID)
	w.ue(rp.sps.id)
	w.flag(false) // dependent_slice_segments_enabled_flag
	w.flag(false) // output_flag_present_flag
	w.u(0, 3)     // num_extra_slice_header_bits
	w.flag(false) // sign_data_hiding_enabled_flag
	w.flag(false) // cabac_init_present_flag
	w.ue(0)       // num_ref_idx_l0_default_active_minus1
	w.ue(0)       // num_ref_idx_l1_default_active_minus1
	w.se(0)       // init_qp_minus26
	w.flag(false) // constrained_intra_pred_flag
	w.flag(false) // transform_skip_enabled_flag
	w.flag(false) // cu_qp_delta_enabled_flag
	w.se(0)       // pps_cb_qp_offset
	w.se(0)       // pps_cr_qp_offset
	w.flag(false) // pps_slice_chroma_qp_offsets_present_flag
	w.flag(false) // weighted_pred_flag
	w.flag(false) // weighted_bipred_flag
	w.flag(false) // transquant_bypass_enabled_flag
	w.flag(false) // tiles_enabled_flag
	w.flag(false) // entropy_coding_sync_enabled_flag
	w.flag(false) // pps_loop_filter_across_slices_enabled_flag
	w.flag(true)  // deblocking_filter_control_present_flag
	w.flag(false) // deblocking_filter_override_enabled_flag
	w.flag(true)  // pps_deblocking_filter_disabled_flag
	w.flag(false) // pps_scaling_list_data_present_flag
	w.flag(false) // lists_modification_present_flag
	w.ue(0)       // log2_parallel_merge_level_minus2
	w.flag(false) // slice_segment_header_extension_present_flag
	w.flag(false) // pps_extension_present_flag
	w.alignOne()
	return escape(w.b)
}

// Context initValues for a P slice without cabac_init_flag (initType 1), Tables 9-11 and 9-13.
var (
	splitCUFlagInit = [3]int{107, 139, 126}
	cuSkipFlagInit  = [3]int{197, 185, 201}
)

// skipData codes slice_segment_data for a picture of skipped coding units: the largest that fit, quadtree splits
// only where a coding tree block crosses the picture's right or bottom edge.
func (rp *Repeater) skipData() []byte {
	s := rp.sps
	const qp = 26 // 26 + init_qp_minus26 + slice_qp_delta
	var split, skip [3]cabacContext
	for i := range split {
		split[i] = initContext(splitCUFlagInit[i], qp)
		skip[i] = initContext(cuSkipFlagInit[i], qp)
	}
	gridW, gridH := (s.width+1<<s.minCbLog2-1)>>s.minCbLog2, (s.height+1<<s.minCbLog2-1)>>s.minCbLog2
	depth := make([]int8, gridW*gridH) // -1: not coded yet
	for i := range depth {
		depth[i] = -1
	}
	at := func(x, y int) int { return (y>>s.minCbLog2)*gridW + x>>s.minCbLog2 }
	coded := func(x, y int) bool { return x >= 0 && y >= 0 && x < s.width && y < s.height && depth[at(x, y)] >= 0 }
	w := &bitWriter{}
	e := newCabacEncoder(w)
	var quadtree func(x, y, log2, d int)
	quadtree = func(x, y, log2, d int) {
		size := 1 << log2
		var splitHere bool
		if x+size <= s.width && y+size <= s.height && log2 > s.minCbLog2 {
			inc := 0
			if coded(x-1, y) && int(depth[at(x-1, y)]) > d {
				inc++
			}
			if coded(x, y-1) && int(depth[at(x, y-1)]) > d {
				inc++
			}
			e.decision(&split[inc], 0)
		} else {
			splitHere = log2 > s.minCbLog2
		}
		if splitHere {
			half := size / 2
			for _, c := range [4][2]int{{x, y}, {x + half, y}, {x, y + half}, {x + half, y + half}} {
				if c[0] < s.width && c[1] < s.height {
					quadtree(c[0], c[1], log2-1, d+1)
				}
			}
			return
		}
		inc := 0
		if coded(x-1, y) {
			inc++ // every coded unit here is skipped
		}
		if coded(x, y-1) {
			inc++
		}
		e.decision(&skip[inc], 1)
		for yy := y; yy < min(y+size, s.height); yy += 1 << s.minCbLog2 {
			for xx := x; xx < min(x+size, s.width); xx += 1 << s.minCbLog2 {
				depth[at(xx, yy)] = int8(d)
			}
		}
	}
	ctb := 1 << s.ctbLog2
	cols, rows := (s.width+ctb-1)/ctb, (s.height+ctb-1)/ctb
	for i := 0; i < cols*rows; i++ {
		quadtree(i%cols*ctb, i/cols*ctb, s.ctbLog2, 0)
		if i == cols*rows-1 {
			e.terminate(1) // end_of_slice_segment_flag
		} else {
			e.terminate(0)
		}
	}
	w.alignZero()
	return w.b
}
