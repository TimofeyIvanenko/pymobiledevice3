// screen-publisher publishes the iPhone screen from pymobiledevice3's HTTP source to LiveKit.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/livekit/mediatransportutil/pkg/pacer"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4/pkg/media"

	hevc "pymobiledevice3/webrtc-publisher/internal/media"
)

const (
	keyframeGap  = time.Second
	replayWait   = 350 * time.Millisecond
	repeatCheck  = 250 * time.Millisecond
	minFrameTime = 5 * time.Millisecond
	maxFrameTime = 200 * time.Millisecond
	pacerBitrate = 20_000_000
	// A replay larger than this would stall the link for seconds; past it a joining viewer waits for the next IDR.
	maxGOPBytes = 4 << 20
	// Skipped pictures maintain decoder activity while the source is quiet.
	repeatAfter = 2 * time.Second
	repeatEvery = time.Second
	// After a repeat the phone's frames wait for its IDR; it is asked for at most this often meanwhile.
	resyncAskGap = 500 * time.Millisecond
)

type writeKind int

const (
	live     writeKind = iota // a picture of the phone's, as it comes
	replayed                  // the cached GOP, sent again quickly
	repeated                  // our skipped picture on a still screen
)

type config struct {
	livekitURL     string
	tokenFile      string
	source         string
	sourcePassword string
	sourceCA       string
	sourceClient   *http.Client
}

func main() {
	var cfg config
	flag.StringVar(&cfg.livekitURL, "livekit-url", "", "LiveKit server URL")
	flag.StringVar(&cfg.tokenFile, "token-file", "", "File containing the publisher JWT")
	flag.StringVar(&cfg.source, "source", "", "pymobiledevice3 serve-web base URL")
	cfg.sourceCA = os.Getenv("PYMOBILEDEVICE3_LIVEKIT_SOURCE_CA")
	cfg.sourcePassword = os.Getenv("PYMOBILEDEVICE3_LIVEKIT_SOURCE_PASSWORD")
	flag.Parse()
	if cfg.livekitURL == "" || cfg.tokenFile == "" || cfg.source == "" {
		log.Fatal("-livekit-url, -token-file and -source are required")
	}
	var err error
	cfg.sourceClient, err = newSourceClient(cfg)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	pic := &picture{params: map[int][]byte{}}
	backoff := time.Second
	for ctx.Err() == nil {
		started := time.Now()
		err := runSession(ctx, cfg, pic)
		if ctx.Err() != nil {
			break
		}
		if time.Since(started) > time.Minute {
			backoff = time.Second
		}
		log.Printf("session ended: %v; next in %s", err, backoff)
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

// session is one room connection and one /stream.bin read.
type session struct {
	cfg          config
	track        sampleWriter
	room         *lksdk.Room
	ctx          context.Context
	sourceOnline bool
	lastKeyAsk   atomic.Int64
	*picture
	lastWrite      time.Time
	frames         int
	repeats        int
	held           int // the phone's pictures dropped while waiting for its IDR after repeats
	bytes          int
	statsAt        time.Time
	lastPhoneAt    time.Time // the phone's last picture sent
	lastRepeatAt   time.Time
	lastResyncAt   time.Time
	replayRequests chan time.Time

	lastKeyAt           time.Time
	lastReplayStartedAt time.Time
}

type sampleWriter interface {
	WriteSample(media.Sample, *lksdk.SampleWriteOptions) error
}

// picture outlives a session: a room that reconnects while the screen stands still must still have its IDR to give.
type picture struct {
	params map[int][]byte // the latest VPS/SPS/PPS, sent again with every IDR
	codec  decoderConfig
	// The picture since the last IDR, replayed when a subscriber needs a keyframe: on a still screen the phone sends
	// nothing at all and ignores keyframe requests, so a viewer joining then would otherwise wait for motion.
	gop      [][]byte
	gopBytes int
	// Repeats of a still picture (hevc.Repeater), and what they need: the POC of the last picture sent and of the
	// phone's last; whether repeats were sent since the phone's last picture (viewers' references are no longer the
	// phone's, so only its next IDR may follow); whether a picture of the phone's was dropped since its last IDR (then
	// not even a replay of the GOP gives the phone's references back).
	repeater    *hevc.Repeater
	repeaterFor string // the SPS and PPS it was made for
	poc         int
	phonePOC    int
	diverged    bool
	broken      bool
}

func runSession(ctx context.Context, cfg config, pic *picture) error {
	readCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	s := &session{cfg: cfg, picture: pic, ctx: readCtx, replayRequests: make(chan time.Time, 1),
		lastPhoneAt: time.Now(), sourceOnline: true}
	if err := s.loadCodec(readCtx); err != nil {
		return err
	}
	rawToken, err := os.ReadFile(cfg.tokenFile)
	if err != nil {
		return fmt.Errorf("read publisher token: %w", err)
	}
	token := strings.TrimSpace(string(rawToken))
	if token == "" {
		return errors.New("publisher token file is empty")
	}
	room := lksdk.NewRoom(&lksdk.RoomCallback{OnDisconnected: cancel})
	rtpPacer := pacer.NewPacerFactory(pacer.LeakyBucketPacer, pacer.WithBitrate(pacerBitrate))
	if err := room.JoinWithContextAndToken(readCtx, cfg.livekitURL, token, lksdk.WithPacer(rtpPacer)); err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer room.Disconnect()
	s.room = room
	log.Printf("joined room %s as %s", room.Name(), room.LocalParticipant.Identity())

	if err := s.ensureVideoTrack(); err != nil {
		return err
	}

	return s.readStream(readCtx)
}

// onRTCP coalesces subscriber requests for a new keyframe and a possible GOP replay.
func (s *session) onRTCP(p rtcp.Packet) {
	switch p.(type) {
	case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
	default:
		return
	}
	requestedAt := time.Now()
	now := requestedAt.UnixNano()
	last := s.lastKeyAsk.Load()
	if now-last < int64(keyframeGap) || !s.lastKeyAsk.CompareAndSwap(last, now) {
		return
	}
	select {
	case s.replayRequests <- requestedAt:
	default:
	}
	s.askPhoneForKeyframe("subscriber")
}

// askPhoneForKeyframe requests a fresh IDR through serve-web's /pli.
func (s *session) askPhoneForKeyframe(why string) {
	go func() {
		ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
		defer cancel()
		resp, err := s.cfg.requestSource(ctx, http.MethodPost, "/pli")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
				err = fmt.Errorf("HTTP %d", resp.StatusCode)
			}
		}
		log.Printf("keyframe asked of the phone (%s): %v", why, err)
	}()
}

func (s *session) readStream(ctx context.Context) error {
	resp, err := s.cfg.requestSource(ctx, http.MethodGet, "/stream.bin")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	defer func() {
		if ctx.Err() == nil {
			s.resetPicture()
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("/stream.bin: HTTP %d", resp.StatusCode)
	}
	r := bufio.NewReader(resp.Body)
	s.statsAt = time.Now()
	units := make(chan sourceMessage, 256)
	go readSourceMessages(ctx, r, units)
	// One goroutine writes the track, so a replay never interleaves with a live frame.
	repeat := time.NewTicker(repeatCheck)
	defer repeat.Stop()
	var replayDue <-chan time.Time
	var requestedAt time.Time
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-repeat.C:
			if len(units) != 0 {
				continue
			}
			if err := s.repeatIfStill(); err != nil {
				return err
			}
		case msg, ok := <-units:
			if !ok {
				return io.EOF
			}
			if err := s.handleSourceMessage(msg); err != nil {
				return err
			}
		case request := <-s.replayRequests:
			if replayDue == nil && !s.lastKeyAt.After(request) && !s.lastReplayStartedAt.After(request) {
				requestedAt = request
				replayDue = time.After(max(0, time.Until(request.Add(replayWait))))
			}
		case <-replayDue:
			replayDue = nil
			// Process already-read source messages before replaying older frames.
			for queued := len(units); !s.lastKeyAt.After(requestedAt); queued-- {
				if err := ctx.Err(); err != nil {
					return err
				}
				if queued == 0 {
					if err := s.replayGOP(); err != nil {
						return err
					}
					break
				}
				if err := s.handleSourceMessage(<-units); err != nil {
					return err
				}
			}
		}
	}
}

// writeAccessUnit turns length-prefixed NAL units into one Annex-B sample, with the parameter sets in front of an IDR.
func (s *session) writeAccessUnit(au []byte, receivedAt time.Time) error {
	var nals [][]byte
	key := false
	for len(au) > 0 {
		if len(au) < 4 {
			return errors.New("truncated HEVC NAL length")
		}
		n := int(binary.BigEndian.Uint32(au))
		if n < 2 || 4+n > len(au) {
			return fmt.Errorf("bad NAL length %d in a %d-byte unit", n, len(au))
		}
		nal := au[4 : 4+n]
		au = au[4+n:]
		typ := hevc.NalType(nal)
		switch typ {
		case hevc.NalVPS, hevc.NalSPS, hevc.NalPPS:
			if previous := s.params[typ]; previous != nil && !bytes.Equal(previous, nal) {
				s.resetPicture()
				s.broken = true
			}
			s.params[typ] = append([]byte(nil), nal...)
			continue
		}
		key = key || hevc.IsKey(typ)
		nals = append(nals, nal)
	}
	if len(nals) == 0 {
		return nil
	}
	if !key && (s.diverged || s.broken) {
		// Viewers' last picture is a repeat of ours, which this picture of the phone's does not reference.
		s.broken = true
		s.held++
		if time.Since(s.lastResyncAt) >= resyncAskGap {
			s.lastResyncAt = time.Now()
			s.askPhoneForKeyframe("decoder resync")
		}
		return nil
	}
	if key {
		s.diverged, s.broken = false, false
		s.updateRepeater()
		if err := s.ensureVideoTrack(); err != nil {
			return err
		}
	}
	if s.repeater != nil {
		for _, nal := range nals {
			if poc, ok := s.repeater.POC(nal); ok {
				s.poc, s.phonePOC = poc, poc
				break
			}
		}
	}
	s.lastPhoneAt = time.Now()
	if key {
		withParams := make([][]byte, 0, len(nals)+3)
		for _, typ := range []int{hevc.NalVPS, hevc.NalSPS, hevc.NalPPS} {
			if params := s.params[typ]; params != nil {
				withParams = append(withParams, params)
			}
		}
		nals = append(withParams, nals...)
	}
	sample := hevc.AnnexB(nals...)
	if key {
		clear(s.gop)
		s.gop, s.gopBytes = s.gop[:0], 0
	}
	if key || s.gop != nil {
		if s.gopBytes+len(sample) > maxGOPBytes {
			// Too long since the last IDR to replay. The screen is moving now, and a moving screen answers a keyframe request at
			// once, so ask for a fresh IDR to start a new cache from.
			s.gop, s.gopBytes = nil, 0
			s.askPhoneForKeyframe("cache full")
		} else {
			s.gop = append(s.gop, sample)
			s.gopBytes += len(sample)
		}
	}
	if err := s.write(sample, live); err != nil {
		return err
	}
	if key {
		s.lastKeyAt = receivedAt
	}
	return nil
}

// updateRepeater makes a repeater for the phone's current SPS and PPS, if they changed.
func (s *session) updateRepeater() {
	sps, pps := s.params[hevc.NalSPS], s.params[hevc.NalPPS]
	if sps == nil || pps == nil || string(sps)+string(pps) == s.repeaterFor {
		return
	}
	s.repeaterFor = string(sps) + string(pps)
	rp, err := hevc.NewRepeater(sps, pps)
	if err != nil {
		log.Printf("no repeats of a still picture: %v", err)
	}
	s.repeater = rp
}

// repeatIfStill sends a skipped picture once the phone has sent nothing for a while (see hevc.Repeater).
func (s *session) repeatIfStill() error {
	now := time.Now()
	if !s.sourceOnline || s.repeater == nil || s.gop == nil || now.Sub(s.lastPhoneAt) < repeatAfter || now.Sub(s.lastRepeatAt) < repeatEvery {
		return nil
	}
	s.poc++
	s.diverged = true
	s.lastRepeatAt = now
	return s.write(hevc.AnnexB(s.repeater.Picture(s.poc)...), repeated)
}

// replayGOP sends the cached IDR and every frame after it again, quickly, so a subscriber that asked for a keyframe
// rebuilds the current picture; one that was already watching ends on the same picture.
func (s *session) replayGOP() error {
	if !s.sourceOnline || len(s.gop) == 0 {
		return nil
	}
	log.Printf("replaying %d frames (%d kB) for a keyframe request", len(s.gop), s.gopBytes/1000)
	startedAt := time.Now()
	for _, sample := range s.gop {
		if err := s.write(sample, replayed); err != nil {
			return err
		}
	}
	s.lastReplayStartedAt = startedAt
	// Every viewer now has the phone's references again, unless a picture of the phone's was dropped after them.
	s.poc = s.phonePOC
	s.diverged = s.broken
	return nil
}

func (s *session) write(sample []byte, kind writeKind) error {
	now := time.Now()
	d := now.Sub(s.lastWrite)
	if s.lastWrite.IsZero() || d < minFrameTime || kind == replayed {
		d = minFrameTime
	}
	d = min(d, maxFrameTime)
	s.lastWrite = now
	if err := s.track.WriteSample(media.Sample{Data: sample, Duration: d}, nil); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	if kind == replayed {
		return nil
	}
	if kind == repeated {
		s.repeats++
	} else {
		s.frames++
	}
	s.bytes += len(sample)
	if el := now.Sub(s.statsAt); el >= 10*time.Second {
		log.Printf("sent %.1f fps (+%d repeats, %d held for an IDR), %.0f kbit/s, GOP %d frames", float64(s.frames)/el.Seconds(), s.repeats, s.held, float64(s.bytes)*8/el.Seconds()/1000, len(s.gop))
		s.frames, s.repeats, s.held, s.bytes, s.statsAt = 0, 0, 0, 0, now
	}
	return nil
}
