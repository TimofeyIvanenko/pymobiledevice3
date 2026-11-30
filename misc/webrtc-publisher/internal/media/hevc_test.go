package media

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// decodeArgs are ffmpeg's arguments to decode in to raw pictures in out; FFMPEG_HW=videotoolbox (or another hwaccel)
// decodes on the hardware, as a browser does, and fails rather than falling back to software.
func decodeArgs(in, out string) []string {
	if hw := os.Getenv("FFMPEG_HW"); hw != "" {
		format := hw
		if hw == "videotoolbox" {
			format = "videotoolbox_vld"
		}
		return []string{"-v", "error", "-hwaccel", hw, "-hwaccel_output_format", format, "-i", in, "-vf", "hwdownload,format=nv12", "-f", "rawvideo", out}
	}
	return []string{"-v", "error", "-err_detect", "explode", "-i", in, "-f", "rawvideo", "-pix_fmt", "yuv420p", out}
}

// AccessUnit is one encoded picture: its NAL units in order.
type AccessUnit struct {
	NALs [][]byte
	Key  bool
}

// captureUnits reads 88 synthetic 752x1344 HEVC pictures generated with FFmpeg testsrc2 and libx265
// in one GOP without B-frames. Every picture and its NAL units are prefixed with a 4-byte length.
func captureUnits(t *testing.T) []*AccessUnit {
	t.Helper()
	d, err := os.ReadFile("testdata/capture.au")
	if err != nil {
		t.Fatal(err)
	}
	var out []*AccessUnit
	for len(d) >= 4 {
		n := int(binary.BigEndian.Uint32(d))
		unit, au := d[4:4+n], &AccessUnit{}
		for len(unit) >= 4 {
			m := int(binary.BigEndian.Uint32(unit))
			nal := unit[4 : 4+m]
			au.NALs = append(au.NALs, nal)
			au.Key = au.Key || IsKey(NalType(nal))
			unit = unit[4+m:]
		}
		out = append(out, au)
		d = d[4+n:]
	}
	return out
}

// repeaterFor finds the capture's first IDR and the parameter sets in front of it.
func repeaterFor(t *testing.T, units []*AccessUnit) (*Repeater, int) {
	t.Helper()
	for i, au := range units {
		if !au.Key {
			continue
		}
		var spsNAL, ppsNAL []byte
		for _, nal := range au.NALs {
			switch NalType(nal) {
			case NalSPS:
				spsNAL = nal
			case NalPPS:
				ppsNAL = nal
			}
		}
		rp, err := NewRepeater(spsNAL, ppsNAL)
		if err != nil {
			t.Fatal(err)
		}
		return rp, i
	}
	t.Fatal("no IDR in the capture")
	return nil, 0
}

func lastPOC(t *testing.T, rp *Repeater, au *AccessUnit) int {
	t.Helper()
	for _, nal := range au.NALs {
		if poc, ok := rp.POC(nal); ok {
			return poc
		}
	}
	t.Fatal("no first slice in the unit")
	return 0
}

func TestFixturePOCsCountUpByOne(t *testing.T) {
	units := captureUnits(t)
	rp, first := repeaterFor(t, units)
	prev := -1
	for _, au := range units[first:] {
		poc := lastPOC(t, rp, au)
		if au.Key {
			if poc != 0 {
				t.Fatalf("an IDR has POC %d", poc)
			}
		} else if poc != prev+1 {
			t.Fatalf("POC %d after %d", poc, prev)
		}
		prev = poc
	}
}

// FFmpeg decodes the fixture followed by three repeated pictures. The repeats match
// the fixture's last picture byte for byte in luma and chroma.
func TestSkippedPicturesDecodeToThePreviousPicture(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	units := captureUnits(t)
	rp, first := repeaterFor(t, units)
	var stream bytes.Buffer
	for _, au := range units[first:] {
		stream.Write(AnnexB(au.NALs...))
	}
	poc := lastPOC(t, rp, units[len(units)-1])
	for i := 1; i <= 3; i++ {
		for _, nal := range rp.Picture(poc + i) {
			stream.Write([]byte{0, 0, 0, 1})
			stream.Write(nal)
		}
	}
	dir := t.TempDir()
	in, out := filepath.Join(dir, "in.h265"), filepath.Join(dir, "out.yuv")
	if err := os.WriteFile(in, stream.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(ffmpeg, decodeArgs(in, out)...)
	if msg, err := cmd.CombinedOutput(); err != nil || len(msg) > 0 {
		t.Fatalf("ffmpeg: %v %s", err, msg)
	}
	yuv, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	real := len(units) - first
	size := len(yuv) / (real + 3)
	if size == 0 || len(yuv) != (real+3)*size {
		t.Fatalf("%d bytes decoded, not %d pictures", len(yuv), real+3)
	}
	last := yuv[(real-1)*size : real*size]
	for i := 0; i < 3; i++ {
		if got := yuv[(real+i)*size : (real+i+1)*size]; !bytes.Equal(got, last) {
			t.Fatalf("our picture %d differs from the fixture's last picture", i+1)
		}
	}
	if prev := yuv[(real-2)*size : (real-1)*size]; bytes.Equal(prev, last) {
		t.Log("the capture's last two pictures are equal, so the check is weaker")
	}
}

func splitAnnexB(b []byte) [][]byte {
	var nals [][]byte
	start := -1
	for i := 0; i+3 <= len(b); i++ {
		if b[i] == 0 && b[i+1] == 0 && b[i+2] == 1 {
			if start >= 0 {
				nals = append(nals, bytes.TrimRight(b[start:i], "\x00"))
			}
			start = i + 3
			i += 2
		}
	}
	if start >= 0 {
		nals = append(nals, b[start:])
	}
	return nils(nals)
}

func nils(nals [][]byte) [][]byte {
	out := nals[:0]
	for _, n := range nals {
		if len(n) > 0 {
			out = append(out, n)
		}
	}
	return out
}

// Other phones' sizes and other encoders' choices (CTB 16/32/64, wavefronts or not): a moving test picture encoded
// without B-frames, three of ours after it, and ours must be its last picture.
func TestSkippedPicturesAcrossSizesAndEncoders(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	cases := []struct {
		name, size string
		enc        []string
	}{
		{"videotoolbox SE", "752x1344", []string{"-c:v", "hevc_videotoolbox", "-b:v", "1M"}},
		{"videotoolbox 13", "1170x2532", []string{"-c:v", "hevc_videotoolbox", "-b:v", "1M"}},
		{"videotoolbox 15", "1179x2556", []string{"-c:v", "hevc_videotoolbox", "-b:v", "1M"}},
		{"videotoolbox Pro Max", "1290x2796", []string{"-c:v", "hevc_videotoolbox", "-b:v", "1M"}},
		{"x265 ctu64 XR", "828x1792", []string{"-c:v", "libx265", "-x265-params", "log-level=0:bframes=0:ctu=64"}},
		{"x265 ctu32 wpp", "1284x2778", []string{"-c:v", "libx265", "-x265-params", "log-level=0:bframes=0:ctu=32:wpp=1"}},
		{"x265 ctu16 odd", "642x1138", []string{"-c:v", "libx265", "-x265-params", "log-level=0:bframes=0:ctu=16:min-cu-size=8"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "src.h265")
			args := append([]string{"-v", "error", "-f", "lavfi", "-i", "testsrc2=size=" + c.size + ":rate=30", "-frames:v", "20", "-pix_fmt", "yuv420p"}, c.enc...)
			if msg, err := exec.Command(ffmpeg, append(args, "-f", "hevc", src)...).CombinedOutput(); err != nil {
				t.Skipf("encoder unavailable: %v %s", err, msg)
			}
			b, _ := os.ReadFile(src)
			nals := splitAnnexB(b)
			var spsNAL, ppsNAL []byte
			for _, n := range nals {
				switch NalType(n) {
				case NalSPS:
					spsNAL = n
				case NalPPS:
					ppsNAL = n
				}
			}
			rp, err := NewRepeater(spsNAL, ppsNAL)
			if err != nil {
				t.Fatal(err)
			}
			width, height, err := Dimensions(spsNAL)
			if err != nil {
				t.Fatal(err)
			}
			if probe, err := exec.LookPath("ffprobe"); err == nil {
				expected, err := exec.Command(probe, "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=width,height", "-of", "csv=s=x:p=0", src).Output()
				if err != nil || strings.TrimSpace(string(expected)) != fmt.Sprintf("%dx%d", width, height) {
					t.Fatalf("picture dimensions %dx%d differ from ffprobe %q: %v", width, height, expected, err)
				}
			}
			poc, pictures := -1, 0
			for _, n := range nals {
				if p, ok := rp.POC(n); ok {
					poc = p
					pictures++
				}
			}
			stream := append([]byte(nil), b...)
			for i := 1; i <= 3; i++ {
				stream = append(stream, AnnexB(rp.Picture(poc+i)...)...)
			}
			in, out := filepath.Join(dir, "in.h265"), filepath.Join(dir, "out.yuv")
			_ = os.WriteFile(in, stream, 0o644)
			if msg, err := exec.Command(ffmpeg, decodeArgs(in, out)...).CombinedOutput(); err != nil || len(msg) > 0 {
				t.Fatalf("ffmpeg: %v %s", err, msg)
			}
			yuv, _ := os.ReadFile(out)
			size := len(yuv) / (pictures + 3) // the picture as output: the SPS's coded size less its conformance window
			if size == 0 || len(yuv) != (pictures+3)*size {
				t.Fatalf("%d bytes decoded, not %d pictures", len(yuv), pictures+3)
			}
			last := yuv[(pictures-1)*size : pictures*size]
			if bytes.Equal(yuv[(pictures-2)*size:(pictures-1)*size], last) {
				t.Fatal("the test picture does not move")
			}
			for i := 0; i < 3; i++ {
				if !bytes.Equal(yuv[(pictures+i)*size:(pictures+i+1)*size], last) {
					t.Fatalf("our picture %d differs from the last", i+1)
				}
			}
		})
	}
}
