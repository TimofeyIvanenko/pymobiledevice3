package media

// A CABAC encoder (H.265 9.3.4.3, the encoder flowcharts of the informative clause), just enough to code the few
// syntax elements of a picture whose every coding unit is skipped.

type cabacContext struct {
	state uint8 // pStateIdx
	mps   uint8 // valMps
}

// initContext is the context initialization of 9.3.2.2 for one initValue at slice QP qp.
func initContext(initValue, qp int) cabacContext {
	m := (initValue>>4)*5 - 45
	n := (initValue&15)<<3 - 16
	pre := min(max((m*min(max(qp, 0), 51))>>4+n, 1), 126)
	if pre <= 63 {
		return cabacContext{state: uint8(63 - pre), mps: 0}
	}
	return cabacContext{state: uint8(pre - 64), mps: 1}
}

type cabacEncoder struct {
	w           *bitWriter
	low, rng    uint32
	outstanding int
	first       bool
}

func newCabacEncoder(w *bitWriter) *cabacEncoder {
	return &cabacEncoder{w: w, rng: 510, first: true}
}

func (e *cabacEncoder) putBit(b uint32) {
	if e.first {
		e.first = false
	} else {
		e.w.u(b, 1)
	}
	for ; e.outstanding > 0; e.outstanding-- {
		e.w.u(1-b, 1)
	}
}

func (e *cabacEncoder) renorm() {
	for e.rng < 256 {
		switch {
		case e.low < 256:
			e.putBit(0)
		case e.low >= 512:
			e.low -= 512
			e.putBit(1)
		default:
			e.low -= 256
			e.outstanding++
		}
		e.rng <<= 1
		e.low <<= 1
	}
}

func (e *cabacEncoder) decision(c *cabacContext, bin uint8) {
	lps := uint32(rangeTabLps[c.state][(e.rng>>6)&3])
	e.rng -= lps
	if bin != c.mps {
		e.low += e.rng
		e.rng = lps
		if c.state == 0 {
			c.mps = 1 - c.mps
		}
		c.state = transIdxLps[c.state]
	} else if c.state < 62 {
		c.state++
	}
	e.renorm()
}

// terminate codes end_of_slice_segment_flag and friends; a 1 flushes, and the last bit written then stands for the
// rbsp_stop_one_bit (or alignment_bit_equal_to_one), so only zero bits to the byte boundary follow.
func (e *cabacEncoder) terminate(bin uint8) {
	e.rng -= 2
	if bin == 0 {
		e.renorm()
		return
	}
	e.low += e.rng
	e.rng = 2
	e.renorm()
	e.putBit((e.low >> 9) & 1)
	e.w.u(((e.low>>7)&3)|1, 2)
}

var rangeTabLps = [64][4]uint8{
	{128, 176, 208, 240}, {128, 167, 197, 227}, {128, 158, 187, 216}, {123, 150, 178, 205},
	{116, 142, 169, 195}, {111, 135, 160, 185}, {105, 128, 152, 175}, {100, 122, 144, 166},
	{95, 116, 137, 158}, {90, 110, 130, 150}, {85, 104, 123, 142}, {81, 99, 117, 135},
	{77, 94, 111, 128}, {73, 89, 105, 122}, {69, 85, 100, 116}, {66, 80, 95, 110},
	{62, 76, 90, 104}, {59, 72, 86, 99}, {56, 69, 81, 94}, {53, 65, 77, 89},
	{51, 62, 73, 85}, {48, 59, 69, 80}, {46, 56, 66, 76}, {43, 53, 63, 72},
	{41, 50, 59, 69}, {39, 48, 56, 65}, {37, 45, 54, 62}, {35, 43, 51, 59},
	{33, 41, 48, 56}, {32, 39, 46, 53}, {30, 37, 43, 50}, {29, 35, 41, 48},
	{27, 33, 39, 45}, {26, 31, 37, 43}, {24, 30, 35, 41}, {23, 28, 33, 39},
	{22, 27, 32, 37}, {21, 26, 30, 35}, {20, 24, 29, 33}, {19, 23, 27, 31},
	{18, 22, 26, 30}, {17, 21, 25, 28}, {16, 20, 23, 27}, {15, 19, 22, 25},
	{14, 18, 21, 24}, {14, 17, 20, 23}, {13, 16, 19, 22}, {12, 15, 18, 21},
	{12, 14, 17, 20}, {11, 14, 16, 19}, {11, 13, 15, 18}, {10, 12, 15, 17},
	{10, 12, 14, 16}, {9, 11, 13, 15}, {9, 11, 12, 14}, {8, 10, 12, 14},
	{8, 9, 11, 13}, {7, 9, 11, 12}, {7, 9, 10, 12}, {7, 8, 10, 11},
	{6, 8, 9, 11}, {6, 7, 9, 10}, {6, 7, 8, 9}, {2, 2, 2, 2},
}

var transIdxLps = [64]uint8{
	0, 0, 1, 2, 2, 4, 4, 5, 6, 7, 8, 9, 9, 11, 11, 12,
	13, 13, 15, 15, 16, 16, 18, 18, 19, 19, 21, 21, 22, 22, 23, 24,
	24, 25, 26, 26, 27, 27, 28, 29, 29, 30, 30, 30, 31, 32, 32, 33,
	33, 33, 34, 34, 35, 35, 35, 36, 36, 36, 37, 37, 37, 38, 38, 63,
}
