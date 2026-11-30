package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/livekit/protocol/auth"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/pion/webrtc/v4"
)

func waitFor(t *testing.T, description string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

func freePort(t *testing.T, network string) int {
	t.Helper()
	if network == "udp" {
		listener, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		return listener.LocalAddr().(*net.UDPAddr).Port
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

func testLiveKit(t *testing.T) (string, string, string) {
	t.Helper()
	binary, err := exec.LookPath("livekit-server")
	if err != nil {
		t.Fatal("LIVEKIT_INTEGRATION=1 requires livekit-server on PATH")
	}
	port, udp := freePort(t, "tcp"), freePort(t, "udp")
	key, secret := "integration-key", "integration-secret-for-local-tests-only"
	directory := t.TempDir()
	configuration := filepath.Join(directory, "livekit.yaml")
	contents := fmt.Sprintf("port: %d\nbind_addresses: [127.0.0.1]\nrtc:\n  node_ip: 127.0.0.1\n  use_external_ip: false\n  tcp_port: 0\n  udp_port: %d\n  enable_loopback_candidate: true\nkeys:\n  %s: %s\nlogging:\n  level: warn\n", port, udp, key, secret)
	if err := os.WriteFile(configuration, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	logFile, err := os.Create(filepath.Join(directory, "livekit.log"))
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(binary, "--config", configuration)
	command.Stdout, command.Stderr = logFile, logFile
	if err := command.Start(); err != nil {
		logFile.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		command.Process.Kill()
		command.Wait()
		logFile.Close()
		if t.Failed() {
			body, _ := os.ReadFile(logFile.Name())
			t.Logf("livekit-server: %s", body)
		}
	})
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	client := &http.Client{Timeout: 500 * time.Millisecond}
	waitFor(t, "LiveKit HTTP listener", func() bool {
		response, err := client.Get(base + "/")
		if err != nil {
			return false
		}
		response.Body.Close()
		return response.StatusCode == http.StatusOK
	})
	return fmt.Sprintf("ws://127.0.0.1:%d", port), key, secret
}

func roomToken(t *testing.T, key, secret, identity string, publish bool) string {
	t.Helper()
	grant := &auth.VideoGrant{RoomJoin: true, Room: "bridge-integration"}
	grant.SetCanPublish(publish)
	grant.SetCanSubscribe(!publish)
	grant.SetCanPublishData(false)
	token, err := auth.NewAccessToken(key, secret).SetIdentity(identity).
		SetVideoGrant(grant).ToJWT()
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func testViewer(t *testing.T, url, token string) (*atomic.Int64, *lksdk.Room) {
	t.Helper()
	frames := &atomic.Int64{}
	callbacks := lksdk.NewRoomCallback()
	callbacks.OnTrackSubscribed = func(track *webrtc.TrackRemote, _ *lksdk.RemoteTrackPublication, _ *lksdk.RemoteParticipant) {
		go func() {
			for {
				packet, _, err := track.ReadRTP()
				if err != nil {
					return
				}
				if packet.Marker {
					frames.Add(1)
				}
			}
		}()
	}
	room, err := lksdk.ConnectToRoomWithToken(url, token, callbacks)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(room.Disconnect)
	return frames, room
}

func startTestPublisher(t *testing.T, cfg config) <-chan error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- runSession(ctx, cfg, &picture{params: map[int][]byte{}})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("publisher did not stop")
		}
	})
	return done
}

func TestLiveKitSourceProtocolStillLateJoinAndOffline(t *testing.T) {
	if os.Getenv("LIVEKIT_INTEGRATION") != "1" {
		t.Skip("set LIVEKIT_INTEGRATION=1 to run against a local livekit-server")
	}
	url, key, secret := testLiveKit(t)
	units, codec := capture(t)
	controls := make(chan sourceMessage, 16)
	played := make(chan struct{})
	var initialPlayback sync.Once
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/codec":
			json.NewEncoder(w).Encode(codec)
		case "/pli":
			w.WriteHeader(http.StatusOK)
		case "/stream.bin":
			w.Header().Set("Content-Type", "application/octet-stream")
			for i, au := range units {
				kind := byte(1)
				if i == 0 {
					kind = 2
				}
				if _, err := w.Write(sourceFrame(kind, au)); err != nil {
					return
				}
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-time.After(time.Second / 60):
				}
			}
			initialPlayback.Do(func() { close(played) })
			for {
				select {
				case <-r.Context().Done():
					return
				case msg := <-controls:
					if _, err := w.Write(sourceFrame(msg.kind, msg.body)); err != nil {
						return
					}
					w.(http.Flusher).Flush()
				}
			}
		}
	}))
	t.Cleanup(source.Close)
	tokenFile := filepath.Join(t.TempDir(), "publisher.jwt")
	if err := os.WriteFile(tokenFile, []byte(roomToken(t, key, secret, "phone", true)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	early, earlyRoom := testViewer(t, url, roomToken(t, key, secret, "early-viewer", false))
	cfg := config{source: source.URL, sourceClient: source.Client(), livekitURL: url, tokenFile: tokenFile}
	done := startTestPublisher(t, cfg)
	waitFor(t, "early viewer video", func() bool { return early.Load() >= 10 })
	select {
	case <-played:
	case <-time.After(10 * time.Second):
		t.Fatal("source did not finish initial motion")
	}
	time.Sleep(3 * time.Second)
	still := early.Load()
	waitFor(t, "synthetic picture", func() bool { return early.Load() > still })
	late, _ := testViewer(t, url, roomToken(t, key, secret, "late-viewer", false))
	waitFor(t, "late viewer on a still source", func() bool { return late.Load() > 5 })
	controls <- sourceMessage{kind: 4, body: []byte(`{"rotation":90}`)}
	controls <- sourceMessage{kind: 5, body: []byte(`{"online":false}`)}
	time.Sleep(1500 * time.Millisecond)
	offline := early.Load()
	time.Sleep(1500 * time.Millisecond)
	if early.Load() != offline {
		t.Fatal("offline source kept emitting synthetic pictures or GOP replays")
	}
	controls <- sourceMessage{kind: 5, body: []byte(`{"online":true}`)}
	controls <- sourceMessage{kind: 2, body: units[0]}
	waitFor(t, "video after source recovery", func() bool { return early.Load() > offline })
	controls <- sourceMessage{kind: 5, body: []byte(`{"online":false,"disconnected":true}`)}
	select {
	case err := <-done:
		if !errors.Is(err, errSourceDisconnected) {
			t.Fatalf("expected source disconnect, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("publisher did not exit after source disconnect")
	}
	replacement := tokenFile + ".new"
	if err := os.WriteFile(replacement, []byte(roomToken(t, key, secret, "phone-next", true)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, tokenFile); err != nil {
		t.Fatal(err)
	}
	beforeRejoin := early.Load()
	startTestPublisher(t, cfg)
	waitFor(t, "publication using the replacement token", func() bool {
		return earlyRoom.GetParticipantByIdentity("phone-next") != nil && early.Load() > beforeRejoin
	})
}
