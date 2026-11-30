package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4/pkg/media"

	hevc "pymobiledevice3/webrtc-publisher/internal/media"
)

type sampleRecorder struct {
	samples []media.Sample
}

func (r *sampleRecorder) WriteSample(sample media.Sample, _ *lksdk.SampleWriteOptions) error {
	sample.Data = bytes.Clone(sample.Data)
	r.samples = append(r.samples, sample)
	return nil
}

func capture(t *testing.T) ([][]byte, decoderConfig) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "internal", "media", "testdata", "capture.au"))
	if err != nil {
		t.Fatal(err)
	}
	var units [][]byte
	params := map[int][]byte{}
	for len(data) > 0 {
		n := int(binary.BigEndian.Uint32(data))
		au := data[4 : 4+n]
		units = append(units, au)
		for tail := au; len(tail) > 0; {
			m := int(binary.BigEndian.Uint32(tail))
			nal := tail[4 : 4+m]
			typ := hevc.NalType(nal)
			if typ == hevc.NalVPS || typ == hevc.NalSPS || typ == hevc.NalPPS {
				params[typ] = nal
			}
			tail = tail[4+m:]
		}
		data = data[4+n:]
	}
	record := make([]byte, 23)
	record[0], record[1], record[12], record[21], record[22] = 1, 1, 120, 0xff, 3
	for _, typ := range []int{hevc.NalVPS, hevc.NalSPS, hevc.NalPPS} {
		nal := params[typ]
		if len(nal) == 0 {
			t.Fatalf("capture has no NAL type %d", typ)
		}
		record = append(record, 0x80|byte(typ), 0, 1, byte(len(nal)>>8), byte(len(nal)))
		record = append(record, nal...)
	}
	return units, decoderConfig{Codec: "hev1.1.6.L120.B0", Description: record}
}

func sourceFrame(kind byte, body []byte) []byte {
	frame := make([]byte, 5, 5+len(body))
	binary.BigEndian.PutUint32(frame, uint32(len(body)+1))
	frame[4] = kind
	return append(frame, body...)
}

func recordingSession(t *testing.T) (*session, *sampleRecorder, [][]byte, decoderConfig) {
	t.Helper()
	units, cfg := capture(t)
	writer := &sampleRecorder{}
	s := &session{cfg: config{sourceClient: http.DefaultClient}, picture: &picture{params: map[int][]byte{}}, track: writer, sourceOnline: true,
		replayRequests: make(chan time.Time, 1), statsAt: time.Now(), ctx: context.Background()}
	body, _ := json.Marshal(cfg)
	if err := s.applyCodec(body); err != nil {
		t.Fatal(err)
	}
	return s, writer, units, cfg
}

func feedCapture(t *testing.T, s *session, units [][]byte) {
	t.Helper()
	for i, au := range units {
		kind := byte(1)
		if i == 0 {
			kind = 0
		}
		if err := s.handleSourceMessage(sourceMessage{kind: kind, body: au}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFramingRejectsMalformedMessages(t *testing.T) {
	for _, frame := range [][]byte{
		{0, 0, 0}, {0, 0, 0, 0}, {0, 0, 0, 1, 0}, {1, 0, 0, 1}, {0, 0, 0, 3, 1, 2}, sourceFrame(6, []byte("{}")),
	} {
		if _, err := readSourceMessage(bytes.NewReader(frame)); err == nil {
			t.Fatalf("accepted malformed frame %x", frame)
		}
	}
}

func TestFramingPreservesEveryMessageAndTerminalErrorInOrder(t *testing.T) {
	var stream []byte
	for kind := byte(0); kind <= 5; kind++ {
		stream = append(stream, sourceFrame(kind, []byte{kind, 42})...)
	}
	messages := make(chan sourceMessage, 256)
	readSourceMessages(context.Background(), bytes.NewReader(stream), messages)
	for kind := byte(0); kind <= 5; kind++ {
		msg := <-messages
		if msg.err != nil || msg.kind != kind || !bytes.Equal(msg.body, []byte{kind, 42}) {
			t.Fatalf("message %d: %+v", kind, msg)
		}
	}
	if msg := <-messages; !errors.Is(msg.err, io.EOF) {
		t.Fatalf("terminal message: %+v", msg)
	}
}

func TestSourceControlMessagesDoNotBecomeVideoOrFakeFreshness(t *testing.T) {
	s, writer, units, _ := recordingSession(t)
	feedCapture(t, s, units)
	s.lastPhoneAt = time.Now().Add(-3 * time.Second)
	if err := s.repeatIfStill(); err != nil || s.repeats != 1 {
		t.Fatalf("still repeat: %v, count %d", err, s.repeats)
	}
	count := len(writer.samples)
	for _, msg := range []sourceMessage{{kind: 4, body: []byte(`{"rotation":90}`)}, {kind: 5, body: []byte(`{"online":false}`)}} {
		if err := s.handleSourceMessage(msg); err != nil {
			t.Fatal(err)
		}
	}
	s.lastRepeatAt = time.Time{}
	if err := s.repeatIfStill(); err != nil {
		t.Fatal(err)
	}
	if err := s.replayGOP(); err != nil {
		t.Fatal(err)
	}
	if len(writer.samples) != count || s.sourceOnline {
		t.Fatal("source JSON was published, or offline source kept repeating")
	}
	if err := s.handleSourceMessage(sourceMessage{kind: 5, body: []byte(`{"online":true}`)}); err != nil {
		t.Fatal(err)
	}
	if err := s.replayGOP(); err != nil || len(writer.samples) != count+len(units) {
		t.Fatalf("online cache replay: %v, %d samples", err, len(writer.samples))
	}
	if err := s.handleSourceMessage(sourceMessage{kind: 5, body: []byte(`{"online":false,"disconnected":true}`)}); !errors.Is(err, errSourceDisconnected) || s.gop != nil {
		t.Fatal("disconnected source retained a replayable picture")
	}
}

func TestResetAndConfigurationChangesInvalidateReferences(t *testing.T) {
	s, writer, units, cfg := recordingSession(t)
	feedCapture(t, s, units)
	if err := s.handleSourceMessage(sourceMessage{kind: 2, body: units[0]}); err != nil {
		t.Fatal(err)
	}
	if len(s.gop) != 1 || s.diverged || s.broken || s.phonePOC != 0 {
		t.Fatal("reset retained an old GOP or synthetic references")
	}
	count := len(writer.samples)
	cfg.Description = bytes.Clone(cfg.Description)
	cfg.Description[12]++
	body, _ := json.Marshal(cfg)
	if err := s.handleSourceMessage(sourceMessage{kind: 3, body: body}); err != nil {
		t.Fatal(err)
	}
	if s.gop != nil || s.repeater != nil || !s.broken || len(writer.samples) != count {
		t.Fatal("new configuration did not invalidate the old picture")
	}
}

func TestDisplayMetadataDoesNotInterruptThePicture(t *testing.T) {
	s, writer, units, cfg := recordingSession(t)
	feedCapture(t, s, units[:1])
	body, err := json.Marshal(map[string]any{
		"codec":       cfg.Codec,
		"description": cfg.Description,
		"display":     json.RawMessage(`{"width":0,"height":0,"rotation":-90}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.handleSourceMessage(sourceMessage{kind: 3, body: body}); err != nil {
		t.Fatalf("source configuration with display metadata: %v", err)
	}
	for _, metadata := range []string{`{"rotation":90}`, `{"rotation":-90}`, `{"rotation":45}`} {
		if err := s.handleSourceMessage(sourceMessage{kind: 4, body: []byte(metadata)}); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.gop) != 1 || len(writer.samples) != 1 {
		t.Fatal("rotation metadata interrupted the existing picture")
	}
}

func TestInvalidSourceNALsAndJSONFailWithoutWriting(t *testing.T) {
	s, writer, _, _ := recordingSession(t)
	for _, msg := range []sourceMessage{
		{kind: 0, body: []byte{0, 0, 0}}, {kind: 1, body: []byte{0, 0, 0, 1, 42}},
		{kind: 3, body: []byte(`{"codec":"avc1.42"}`)}, {kind: 5, body: []byte(`{"online":"yes"}`)},
	} {
		if err := s.handleSourceMessage(msg); err == nil {
			t.Fatalf("accepted invalid message: %+v", msg)
		}
	}
	if len(writer.samples) != 0 {
		t.Fatal("invalid source messages reached the video track")
	}
}

func TestFeedbackAndCodecUseSourceAuthentication(t *testing.T) {
	_, _, _, cfg := recordingSession(t)
	requests := make(chan string, 4)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, password, ok := r.BasicAuth()
		if !ok || password != "test-source-password" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		requests <- r.URL.Path
		if r.URL.Path == "/codec" {
			json.NewEncoder(w).Encode(cfg)
		}
	}))
	defer source.Close()
	s := &session{cfg: config{source: source.URL, sourceClient: source.Client(), sourcePassword: "test-source-password"},
		picture: &picture{params: map[int][]byte{}}, replayRequests: make(chan time.Time, 1), ctx: context.Background()}
	if err := s.loadCodec(context.Background()); err != nil || <-requests != "/codec" {
		t.Fatalf("authenticated codec: %v", err)
	}
	s.onRTCP(&rtcp.PictureLossIndication{})
	s.onRTCP(&rtcp.FullIntraRequest{})
	select {
	case path := <-requests:
		if path != "/pli" || len(s.replayRequests) != 1 {
			t.Fatal("feedback did not request one keyframe and one fallback")
		}
	case <-time.After(time.Second):
		t.Fatal("feedback request did not reach source")
	}
	select {
	case path := <-requests:
		t.Fatalf("duplicate feedback request: %s", path)
	case <-time.After(20 * time.Millisecond):
	}
}

type replayTestSource struct {
	body io.ReadCloser
}

func (s replayTestSource) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: s.body}, nil
}

type sampleCounter struct {
	frames          atomic.Int64
	firstWriteDelay time.Duration
}

func (c *sampleCounter) WriteSample(media.Sample, *lksdk.SampleWriteOptions) error {
	if c.firstWriteDelay > 0 && c.frames.Load() == 0 {
		time.Sleep(c.firstWriteDelay)
	}
	c.frames.Add(1)
	return nil
}

func TestReplayWaitsForSourceKeyframe(t *testing.T) {
	for _, test := range []struct {
		name      string
		kind      byte
		afterWait int64
	}{
		{name: "fresh keyframe suppresses replay", kind: 0, afterWait: 2},
		{name: "delta does not suppress replay", kind: 1, afterWait: 4},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _, units, _ := recordingSession(t)
				writer := &sampleCounter{}
				s.track = writer
				reader, source := io.Pipe()
				defer source.Close()
				s.cfg.source = "http://source.example"
				s.cfg.sourceClient = &http.Client{Transport: replayTestSource{body: reader}}
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan error, 1)
				go func() { done <- s.readStream(ctx) }()
				defer func() {
					cancel()
					if err := <-done; !errors.Is(err, context.Canceled) {
						t.Errorf("stream stopped: %v", err)
					}
				}()

				if _, err := source.Write(sourceFrame(0, units[0])); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				time.Sleep(time.Millisecond)
				s.replayRequests <- time.Now()
				time.Sleep(replayWait - time.Millisecond)
				synctest.Wait()
				if count := writer.frames.Load(); count != 1 {
					t.Fatalf("frames before fallback deadline: got %d, want 1", count)
				}
				if _, err := source.Write(sourceFrame(test.kind, units[test.kind])); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if count := writer.frames.Load(); count != 2 {
					t.Fatalf("live frame held while waiting: got %d samples, want 2", count)
				}
				time.Sleep(time.Millisecond)
				synctest.Wait()
				if count := writer.frames.Load(); count != test.afterWait {
					t.Fatalf("frames after fallback deadline: got %d, want %d", count, test.afterWait)
				}
			})
		})
	}
}

func TestCachedGOPReplayFulfillsEarlierRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, units, _ := recordingSession(t)
		feedCapture(t, s, units[:2])
		writer := &sampleCounter{firstWriteDelay: 100 * time.Millisecond}
		s.track = writer
		earlier := time.Now()
		time.Sleep(time.Millisecond)
		duringReplay := time.Now().Add(time.Millisecond)
		if err := s.replayGOP(); err != nil {
			t.Fatal(err)
		}

		reader, source := io.Pipe()
		defer source.Close()
		s.cfg.source = "http://source.example"
		s.cfg.sourceClient = &http.Client{Transport: replayTestSource{body: reader}}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- s.readStream(ctx) }()
		defer func() {
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Errorf("stream stopped: %v", err)
			}
		}()

		s.replayRequests <- earlier
		time.Sleep(replayWait + time.Millisecond)
		synctest.Wait()
		if got := writer.frames.Load(); got != 2 {
			t.Fatalf("request before the first replay sent %d samples, want 2", got)
		}

		s.replayRequests <- duringReplay
		time.Sleep(replayWait + time.Millisecond)
		synctest.Wait()
		if got := writer.frames.Load(); got != 4 {
			t.Fatalf("request during the first replay sent %d samples, want 4", got)
		}
	})
}

func TestSampleClockPolicyIsPreserved(t *testing.T) {
	s, writer, _, _ := recordingSession(t)
	s.lastWrite = time.Now().Add(-time.Second)
	if err := s.write([]byte{42}, live); err != nil {
		t.Fatal(err)
	}
	if err := s.write([]byte{43}, replayed); err != nil {
		t.Fatal(err)
	}
	if writer.samples[0].Duration != 200*time.Millisecond || writer.samples[1].Duration != 5*time.Millisecond {
		t.Fatal("changed the reference sample clock policy")
	}
}

func TestQueuedSourceMessagesTakePriority(t *testing.T) {
	for _, test := range []struct {
		name          string
		kind          byte
		unitIndex     int
		stall         time.Duration
		requestReplay bool
		want          int64
	}{
		{name: "fresh keyframe suppresses old replay", kind: 0, stall: replayWait + 50*time.Millisecond, requestReplay: true, want: 2},
		{name: "queued delta still needs replay", kind: 1, unitIndex: 3, stall: replayWait + 50*time.Millisecond, requestReplay: true, want: 6},
		{name: "offline source suppresses replay", kind: 5, stall: replayWait + 50*time.Millisecond, requestReplay: true, want: 1},
		{name: "queued delta suppresses still repeat", kind: 1, unitIndex: 3, stall: repeatAfter + 500*time.Millisecond, want: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			for range 16 {
				synctest.Test(t, func(t *testing.T) {
					s, _, units, _ := recordingSession(t)
					feedCapture(t, s, units[:2])
					writer := &sampleCounter{firstWriteDelay: test.stall}
					s.track = writer
					reader, source := io.Pipe()
					defer source.Close()
					s.cfg.source = "http://source.example"
					s.cfg.sourceClient = &http.Client{Transport: replayTestSource{body: reader}}
					ctx, cancel := context.WithCancel(context.Background())
					done := make(chan error, 1)
					go func() { done <- s.readStream(ctx) }()
					defer func() {
						cancel()
						if err := <-done; !errors.Is(err, context.Canceled) {
							t.Errorf("stream stopped: %v", err)
						}
					}()

					synctest.Wait()
					if test.requestReplay {
						s.replayRequests <- time.Now()
					}
					time.Sleep(10 * time.Millisecond)
					if _, err := source.Write(sourceFrame(1, units[2])); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					time.Sleep(20 * time.Millisecond)
					body := units[test.unitIndex]
					if test.kind == 5 {
						body = []byte(`{"online":false}`)
					}
					if _, err := source.Write(sourceFrame(test.kind, body)); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					time.Sleep(test.stall + 100*time.Millisecond)
					synctest.Wait()
					if got := writer.frames.Load(); got != test.want {
						t.Fatalf("wrote %d samples, want %d", got, test.want)
					}
					if s.repeats != 0 || s.held != 0 {
						t.Fatalf("synthesized %d samples and held %d source frames", s.repeats, s.held)
					}
				})
			}
		})
	}
}

func TestGOPReleasesOlderPicturesOnKeyframe(t *testing.T) {
	s, _, units, _ := recordingSession(t)
	feedCapture(t, s, units[:3])
	if len(s.gop) != 3 {
		t.Fatalf("expected three cached frames, got %d", len(s.gop))
	}
	feedCapture(t, s, units[:1])
	if len(s.gop) != 1 {
		t.Fatalf("expected just the new keyframe, got %d cached frames", len(s.gop))
	}
	for _, old := range s.gop[len(s.gop):cap(s.gop)] {
		if old != nil {
			t.Fatal("the new GOP still retains pictures from the previous one")
		}
	}
}

func TestReplayDoesNotCountAsLiveFrames(t *testing.T) {
	s, writer, units, _ := recordingSession(t)
	feedCapture(t, s, units[:2])
	if err := s.replayGOP(); err != nil {
		t.Fatal(err)
	}
	if len(writer.samples) != 4 || s.frames != 2 {
		t.Fatalf("got %d samples and %d live frames, want 4 and 2", len(writer.samples), s.frames)
	}
}
