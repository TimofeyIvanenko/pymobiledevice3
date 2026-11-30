package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/livekit/protocol/livekit"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/pion/webrtc/v4"

	hevc "pymobiledevice3/webrtc-publisher/internal/media"
)

const maxSourceMessage = 16 << 20

var errSourceDisconnected = errors.New("the phone source disconnected")

type sourceMessage struct {
	kind       byte
	body       []byte
	receivedAt time.Time
	err        error
}

type decoderConfig struct {
	Codec       string `json:"codec"`
	Description []byte `json:"description"`
}

func newSourceClient(cfg config) (*http.Client, error) {
	u, err := url.Parse(cfg.source)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("source must be an HTTP(S) base URL without credentials, query or fragment")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if cfg.sourceCA != "" {
		pem, err := os.ReadFile(cfg.sourceCA)
		if err != nil {
			return nil, fmt.Errorf("source certificate: %w", err)
		}
		roots, err := x509.SystemCertPool()
		if err != nil {
			roots = x509.NewCertPool()
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("source certificate file has no PEM certificates")
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}
	return &http.Client{Transport: transport}, nil
}

func (cfg config) requestSource(ctx context.Context, method, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(cfg.source, "/")+path, nil)
	if err != nil {
		return nil, err
	}
	if cfg.sourcePassword != "" {
		req.SetBasicAuth("", cfg.sourcePassword)
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "text/plain")
	}
	return cfg.sourceClient.Do(req)
}

func readSourceMessage(r io.Reader) (sourceMessage, error) {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return sourceMessage{}, err
	}
	n := binary.BigEndian.Uint32(header[:])
	if n < 2 || n > maxSourceMessage {
		return sourceMessage{}, fmt.Errorf("bad message length %d", n)
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(r, data); err != nil {
		return sourceMessage{}, err
	}
	if data[0] > 5 {
		return sourceMessage{}, fmt.Errorf("unknown source message type %d", data[0])
	}
	return sourceMessage{kind: data[0], body: data[1:], receivedAt: time.Now()}, nil
}

func readSourceMessages(ctx context.Context, r io.Reader, messages chan<- sourceMessage) {
	defer close(messages)
	for {
		msg, err := readSourceMessage(r)
		msg.err = err
		select {
		case messages <- msg:
		case <-ctx.Done():
			return
		}
		if err != nil {
			return
		}
	}
}

func parametersFromHVCC(record []byte) (map[int][]byte, error) {
	if len(record) < 23 || record[0] != 1 || record[21]&3 != 3 {
		return nil, errors.New("expected an hvcC record with four-byte NAL lengths")
	}
	params := make(map[int][]byte)
	arrays := int(record[22])
	record = record[23:]
	for range arrays {
		if len(record) < 3 {
			return nil, io.ErrUnexpectedEOF
		}
		typ, count := int(record[0]&0x3f), int(binary.BigEndian.Uint16(record[1:3]))
		record = record[3:]
		for range count {
			if len(record) < 2 {
				return nil, io.ErrUnexpectedEOF
			}
			n := int(binary.BigEndian.Uint16(record[:2]))
			record = record[2:]
			if n < 2 || n > len(record) || hevc.NalType(record[:n]) != typ {
				return nil, errors.New("invalid NAL in hvcC record")
			}
			if typ == hevc.NalVPS || typ == hevc.NalSPS || typ == hevc.NalPPS {
				params[typ] = append([]byte(nil), record[:n]...)
			}
			record = record[n:]
		}
	}
	if len(record) != 0 || params[hevc.NalVPS] == nil || params[hevc.NalSPS] == nil || params[hevc.NalPPS] == nil {
		return nil, errors.New("hvcC record must contain VPS, SPS and PPS")
	}
	return params, nil
}

func (s *session) loadCodec(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := s.cfg.requestSource(ctx, http.MethodGet, "/codec")
	if err != nil {
		return fmt.Errorf("/codec: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("/codec: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSourceMessage+1))
	if err != nil {
		return err
	}
	if len(body) > maxSourceMessage {
		return errors.New("/codec response too large")
	}
	return s.applyCodec(body)
}

func (s *session) resetPicture() {
	s.gop, s.gopBytes = nil, 0
	s.repeater, s.repeaterFor = nil, ""
	s.poc, s.phonePOC = 0, 0
	s.diverged, s.broken = false, false
	s.lastRepeatAt, s.lastResyncAt = time.Time{}, time.Time{}
}

func (s *session) applyCodec(body []byte) error {
	var next decoderConfig
	if err := json.Unmarshal(body, &next); err != nil {
		return fmt.Errorf("decoder config: %w", err)
	}
	if !strings.HasPrefix(next.Codec, "hev1.") && !strings.HasPrefix(next.Codec, "hvc1.") {
		return errors.New("source codec must be HEVC")
	}
	params, err := parametersFromHVCC(next.Description)
	if err != nil {
		return fmt.Errorf("decoder config: %w", err)
	}
	if s.codec.Codec != "" && (s.codec.Codec != next.Codec || !bytes.Equal(s.codec.Description, next.Description)) {
		s.resetPicture()
		s.broken = true
	}
	s.codec, s.params = next, params
	return s.ensureVideoTrack()
}

func (s *session) handleSourceMessage(msg sourceMessage) error {
	if msg.err != nil {
		return fmt.Errorf("/stream.bin: %w", msg.err)
	}
	switch msg.kind {
	case 0, 1, 2:
		if msg.kind == 2 {
			s.resetPicture()
		}
		s.sourceOnline = true
		return s.writeAccessUnit(msg.body, msg.receivedAt)
	case 3:
		return s.applyCodec(msg.body)
	case 4:
		// Track geometry comes from the SPS.
		return nil
	case 5:
		var event struct {
			Online       *bool `json:"online"`
			Disconnected bool  `json:"disconnected"`
		}
		if err := json.Unmarshal(msg.body, &event); err != nil || event.Online == nil {
			return errors.New("invalid source state message")
		}
		s.sourceOnline = *event.Online && !event.Disconnected
		log.Printf("source online: %t, disconnected: %t", s.sourceOnline, event.Disconnected)
		if event.Disconnected {
			s.resetPicture()
			return errSourceDisconnected
		}
	default:
		return fmt.Errorf("unknown source message type %d", msg.kind)
	}
	return nil
}

func (s *session) ensureVideoTrack() error {
	if s.room == nil {
		return nil
	}
	width, height, err := hevc.Dimensions(s.params[hevc.NalSPS])
	if err != nil {
		return fmt.Errorf("source HEVC dimensions: %w", err)
	}
	if s.track != nil {
		return nil
	}
	track, err := lksdk.NewLocalSampleTrack(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH265, ClockRate: 90000},
		lksdk.WithRTCPHandler(s.onRTCP))
	if err != nil {
		return err
	}
	track.OnBind(func() {
		select {
		case s.replayRequests <- time.Now():
		default:
		}
	})
	_, err = s.room.LocalParticipant.PublishTrack(track, &lksdk.TrackPublicationOptions{
		Name: "screen", Source: livekit.TrackSource_SCREEN_SHARE, VideoWidth: width, VideoHeight: height,
	})
	if err != nil {
		track.Close()
		return fmt.Errorf("publish: %w", err)
	}
	s.track = track
	return nil
}
