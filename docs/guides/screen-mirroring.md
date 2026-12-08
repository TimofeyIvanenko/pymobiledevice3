# Mirroring and Controlling the Screen

pymobiledevice3 can show a device's screen live and let you use it from your computer: tap, swipe,
type, press the hardware buttons, hear its audio and share the clipboard. There are two local viewers
and a LiveKit publisher:

- **`serve-web`**: the screen in any modern browser, on macOS, Linux or Windows, with nothing else
  to install.
- **`serve-vnc`**: a VNC server for macOS Screen Sharing or any VNC client (macOS hosts only).
- **`serve-livekit`**: an H.265 publisher managed alongside the HTTP viewer.

All use the same live video stream Xcode's device window uses, sent by the device itself over the
iOS 17+ tunnel that pymobiledevice3 sets up for you.

## Requirements

- **iOS 27 or later.** Older versions don't send the stream, so these commands refuse to start.
- **Developer Mode** turned on and the **DeveloperDiskImage mounted**
  (`pymobiledevice3 mounter auto-mount`; see [Developer Mode and DDI](cli-recipes.md#developer-mode-and-ddi)).
- No foreground app using the camera or microphone (see [below](#camera-and-microphone)).

## In the browser: `serve-web`

```shell
pymobiledevice3 developer core-device display serve-web
```

Open <http://127.0.0.1:8080/>. The device appears inside a phone frame, live:

![serve-web showing an iPhone in the browser, with the View, Device and Session controls on the left and the Clipboard and Accessibility panels on the right](../assets/screenshots/serve-web.webp)

- **Touch**: click to tap, drag to swipe.
- **Hardware buttons** are drawn on the edges of the frame; click them. The bar under the device
  adds Home, Siri and left/right swipes.
- **Keyboard**: type into the page and the text goes to the device.
- **Sound** plays in the browser (`--no-audio` starts muted; *Enable Sound* turns it back on).
- **View** panel: zoom (`Ctrl+=` / `Ctrl+-` / `Ctrl+0`) and rotate the displayed device.
- **Screenshot** (`Ctrl+P`) saves the current frame as a PNG.
- **Shortcuts & help** (`?`) lists every keyboard shortcut.
- **Style** and the **Accessibility** panel switch light/dark mode, text size, color filters,
  reduce motion, increase contrast and similar settings, like Xcode's environment overrides. They
  change the device's real settings and stay changed after you close the viewer; *Reset all* puts
  the accessibility settings back to their defaults.
- **Clipboard** panel: turn on **Sync**, and text and images copied on the device land in your
  computer's clipboard, while whatever you copied on the computer is on the device by the time you
  paste. Pictures copied out of a rich-text app such as Notes are not shared (copy them from Photos
  instead). The browser only allows clipboard access on `localhost` or with `--https`, asks for
  permission once, and holds device copies made while the tab is in the background until you return.

Video is decoded in the browser itself (WebCodecs), which is why nothing needs to be installed on
the viewing machine.

The native HTTP handlers for touch, buttons and keys return `200` when the input is queued.
When the queue reaches its limit, a `429` response means the command was never queued.
The source keeps capacity for release reports so a backlog of ordinary input does not block an
active touch from ending.

### When the device disconnects

If the device is unplugged or restarts, the command stops with `The device disconnected.` and the
viewer shows *The device disconnected*. Add `--reconnect` to have it wait for the device and start
again by itself; a viewer left open reloads itself and picks the screen back up:

```shell
pymobiledevice3 --reconnect developer core-device display serve-web
```

### Sharing with other machines

By default the viewer only listens on this computer. To reach it from the rest of the network, bind
every interface and **set a password**, because whoever reaches the port can both watch and control
the device:

```shell
pymobiledevice3 developer core-device display serve-web --bind 0.0.0.0 --password 'CHOOSE_ONE' --https
```

`--https` is needed when viewing from another machine: browsers only allow the in-browser video
decoder on `localhost` or over HTTPS. The certificate is self-signed, so the browser warns once;
accept it and the viewer works normally.

## Through LiveKit: `serve-livekit`

This command starts the regular HTTP source and a Go publisher together. The publisher connects
directly to LiveKit and publishes an H.265 screen-share track named `screen`. Use a LiveKit client
to subscribe to the track. The local HTTP viewer provides controls and audio.

Build the helper once with Go 1.26 or later, from this checkout:

```shell
cd misc/webrtc-publisher
go build -o bin/screen-publisher ./cmd/screen-publisher
cd ../..
```

Have your backend issue a publisher JWT for the room and participant identity, with
`roomJoin=true`, `canPublish=true`, `canSubscribe=false` and `canPublishData=false`. Store it
in a file readable only by the publisher's user. Select the device as for `serve-web`.

```shell
pymobiledevice3 --reconnect developer core-device display serve-livekit \
  --publisher misc/webrtc-publisher/bin/screen-publisher \
  --livekit-url wss://livekit.example \
  --token-file /path/to/publisher.jwt
```

`PYMOBILEDEVICE3_LIVEKIT_PUBLISHER`, `PYMOBILEDEVICE3_LIVEKIT_URL` and
`PYMOBILEDEVICE3_LIVEKIT_TOKEN_FILE` are the environment equivalents. The helper rereads the
file when it starts a new room session. Atomically replace the file with a fresh JWT before the
current JWT expires so a new session can join after an interruption. The compiled helper runs
independently of the Go toolchain.

For control by a local backend on Unix, use `--control-socket-dir` with a short directory
owned by the service user and mode `0700`. The source accepts `/touch`, `/button` and
`/key` on the socket named for the connected device's lowercase UDID. The TCP listener
serves the publisher's video and keyframe requests. Use the same directory for processes
serving the same physical device so the source can prevent concurrent listeners.

For a system action, send one `POST /button` with `{"name": "control-center", "state": "press"}`.
Use `app-switcher` for a double Home press, `control-center` for Globe-C, `notifications` for Globe-N,
`screenshot` to save a screenshot on the device, and `keyboard` to show or hide the on-screen keyboard.
`home` and `lock` send the Home and sleep/wake buttons.
The [iPhone keyboard guide](https://support.apple.com/guide/iphone/ipha4375873f/ios) lists the default
system shortcuts and their accessibility settings.

In this Unix socket mode the source finishes a held touch after 12 seconds without another
contact once the input queue drains. This also covers a local controller that disappears
without sending a release. A release already queued is processed first.
A `/touch` release can omit both `x` and `y` to lift the active touch at its last
position. The release has no effect when no touch is held.

The device stream is passed through without full video decoding or transcoding on the host.
The helper uses these video policies:

| Mechanism | Behavior |
| --- | --- |
| Video bitrate offer | Primary tiers are capped at 1,000,000 bps. `--bitrate-cap 0` disables the cap. Use `PYMOBILEDEVICE3_LIVEKIT_BITRATE_CAP` to set it through the environment |
| GOP cache | The current keyframe and dependent frames, up to 4 MiB. Replay is the fallback if a fresh source keyframe has not reached the track within 350 ms of a keyframe request |
| Still-screen pictures | The existing HEVC/CABAC skipped-picture generator starts after 2 seconds without a source picture, then repeats once a second |
| Reference resynchronization | After a synthetic picture, incompatible deltas wait for a keyframe; resync requests are spaced at least 500 ms apart |
| Keyframe feedback | PLI/FIR is forwarded to the HTTP source; subscriber requests are coalesced and limited to once a second |
| Sample clock | The existing 5–200 ms duration clamp, with 5 ms for replay; this is not the device's capture timestamp |
| RTP pacing | The LiveKit SDK smooths bursts of outgoing RTP packets with a 20 Mbps target |
| Recovery | The helper's session retry and the 3-second process restart; `--reconnect` handles the selected phone returning |

The source's ordinary keep-awake, audio-first session setup, RTCP and watchdog remain active.
Audio is available through the HTTP viewer; the LiveKit track carries video. The bitrate cap is
per source instance and applies to video only. Increase it with `--bitrate-cap 2000000` if you
need small text to remain legible during fast motion. The actual bitrate varies with the source.

`--display-id`, `--bind`, `--http-port`, `--password` and `--https` follow `serve-web`.
Port `0` chooses a free local port. Display negotiation and the HTTP viewer use the
source's defaults. With `--https`, the helper trusts
the source's generated public certificate; TLS verification is not disabled. The source password
is passed to the helper in its environment, not its arguments, and is sent as HTTP Basic auth.
Ctrl+C (or SIGTERM on POSIX hosts) stops both parts and removes the temporary public certificate.

The bridge handles key, delta and reset frames (0–2), decoder configuration (3) and
online/disconnected state (5). Decoder configuration and reset invalidate incompatible cached
references. The publisher advertises the initial HEVC SPS dimensions when it joins the room.
Later size changes travel in-band on the same track. In a browser, read `videoWidth` and
`videoHeight` after `loadedmetadata` and update them on the video element's `resize` event.
The HTTP viewer uses rotation messages (4) for its own display.
An explicit offline/disconnected state stops synthetic repeats and replay; retaining a previous
picture does not establish that the phone is still producing new captures.

To test the publisher from `misc/webrtc-publisher`:

```shell
go test ./...
go vet ./...
LIVEKIT_INTEGRATION=1 go test -race ./cmd/screen-publisher -run TestLiveKit
```

The integration test needs `livekit-server` on `PATH` and starts an isolated local server.
The inherited pixel-comparison tests use FFmpeg when available. They cover the preserved
synthetic pictures; the LiveKit test covers early/late subscribers, still pictures, offline and
recovery. Browser/device checks are separate: receiving RTP alone does not prove a browser
decoded the picture. Capacity for 20 phones requires its own load measurement.

## With a VNC client: `serve-vnc` (macOS)

```shell
pymobiledevice3 developer core-device display serve-vnc
```

Then connect to `vnc://127.0.0.1:5901`, for example from Finder with ⌘K, which opens macOS Screen
Sharing. This viewer is macOS-only because it decodes the video on the host with VideoToolbox.

| In the VNC client | On the device |
| --- | --- |
| Click / drag | Tap / swipe |
| Right-click | Home |
| `Ctrl+H` / `Ctrl+L` | Home / Lock |
| `Ctrl+[` / `Ctrl+]` | Volume down / up |
| `Ctrl+\` | Mute |
| `Ctrl+S` | Siri |

Useful options:

- `--audio` plays the device's sound through the Mac's speakers.
- `--share-clipboard` shares text (VNC has no image clipboard). It follows the VNC client's own
  clipboard setting; clients with the Extended Clipboard extension (TigerVNC, noVNC, ...) get full
  UTF-8.
- `--bind 0.0.0.0 --password 'CHOOSE_ONE'` makes it reachable from other machines, with the same
  warning as above.

## Devices with several displays

On a device with more than one built-in display, such as a foldable iPhone, both viewers show the
display in use, and touches go to that display. Both follow the device as it is folded or unfolded,
switching to the other display by themselves, and show an unfolded device in landscape when it is
held that way. `serve-vnc` resizes the VNC client's screen for that, which needs a client supporting
the DesktopSize extension (TigerVNC, noVNC, ...); other clients are disconnected and have to
reconnect.

To show one display regardless, pass its `displayId` from `get-display-info`:

```shell
pymobiledevice3 developer core-device get-display-info
pymobiledevice3 developer core-device display serve-web --display-id 2
```

`monitor-display-info` prints the display information again each time it changes. The touch commands
of `universal-hid-service` (`tap`, `drag`, ...) also act on the display in use; `--touch-service-id`
picks another display's touchscreen, as listed by `universal-hid-service list-connected`.

## Camera and microphone

iOS won't start a mirroring session while a foreground app is using the camera or microphone; Xcode
has the same restriction. If **Camera**, **Voice Memos** or a similar app is in front, the command
explains this in one line and exits. Quit that app and run it again. While mirroring is running,
those apps can't use the sensors and record silence or black video, so stop mirroring before
recording with them.

## Raw stream capture

For analysis or archiving, the stream can be saved as it arrives:

```shell
# Capture 10 seconds of the raw RTP/HEVC packets
pymobiledevice3 developer core-device display start-video-stream /tmp/cap.rtp --duration 10

# In a source checkout: convert to an .h265 file that ffplay or VLC can play
misc/rtp_dump.py /tmp/cap.rtp /tmp/cap.h265
ffplay -framerate 60 /tmp/cap.h265
```

`start-audio-stream` does the same for the device's sound.
