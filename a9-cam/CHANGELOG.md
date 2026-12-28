# Changelog

## 3.3.0

- New: support for firmware that gets the address of its video server only by MQTT (#18), seen with
  `202506101423`. These cameras never connected before. Turn on `mqtt_broker` for them, see the MQTT
  section of the documentation.
- New: **Test** button for each camera in the add-on page. It uses the camera for about 2 minutes
  (snapshot, live view, infrared, RTSP) and downloads the diagnostics file with the results.
- Fix: the RTSP picture stayed black in GNOME Videos and other GStreamer players when the camera sends
  no audio (Audio off, or a camera without microphone). They now get silence.
- Diagnostics: facts about the pictures (size, format, brightness, color, never the picture itself),
  audio packets per stream, and what RTSP players ask for. The same hidden value has the same number
  everywhere in the file.

## 3.2.0

- New: **Motion** sensor in the integration, on for 30 s after each alert of the camera (#19). Only
  newer firmware (2026) sends alerts. Update the integration in HACS too.
- New: MQTT broker for cameras with newer firmware (#19). They restart about every 50 seconds without
  one. It is off by default: turn on `mqtt_broker`, or set `mqtt_forward` if you use the Mosquitto
  add-on. See the MQTT section of the documentation.
- New: with the broker on, the battery level and other state that newer firmware sends only by MQTT.
- New: "Download diagnostics" button in the add-on page, a file to attach to a GitHub issue. Tokens,
  passwords, WiFi names and public IPs are hidden there, and tokens and passwords in the log too.
- The `getDevInfo` answer has all the fields of the real cloud (#18).
- Fix: the firmware version was sometimes missing on the device page.

## 3.1.7

- Fix: the Live button in the add-on page showed nothing (#17). Home Assistant's add-on panel
  compresses the MJPEG stream and removes its boundary, so the browser got no pictures. The page
  now reads the stream itself and shows each picture.

## 3.1.6

- Fix: WebRTC (go2rtc) often froze on the first frame until a reconnect. FFmpeg guesses the frame
  rate from the first frames, and with irregular times it sometimes guessed 90000 fps and sent
  hundreds of copies of each frame. Video times are now whole frames (10 fps), so the guess is right.
- Times start at the first video frame. Audio before it is dropped, so FFmpeg does not fill the
  start with copies of the first frame.

## 3.1.5

- Video and audio times follow the clock. (This did not fix the WebRTC freeze, 3.1.6 does.)

## 3.1.4

- Faster stream start: when the camera answers "busy" (it is still closing the previous stream),
  the add-on asks again every second instead of waiting 5 seconds.
- Frames without the JPEG end marker are dropped, so a broken frame does not show up as a grey image.
- Status LED switch: also sends code 220 (`ledEI`), which newer firmware uses instead of 210.
- Docs: also redirect `*.naxclow.com.cn`, and links for other cameras sold as "A9".

## 3.1.3

- Newer firmware (2024 and later) first asks `getDevInfo`. The add-on now gives the answer that
  works (thanks to 0x3dlux in intx82/a9-v720#51), so these cameras can go on to connect.

## 3.1.2

- Fix: with Audio off, the camera sent no video. Cameras do not start a stream in "video only" mode,
  so the stream now starts with audio and switches to video only after the first frame.

## 3.1.1

- Integration: an existing setup follows the add-on to its new port (8557) instead of showing
  "A9 Camera discovered" again. Only one setup is allowed.

## 3.1.0

- New: Audio switch per camera. Off asks the camera for video only, so no audio leaves it (#13).
- New: web UI, MJPEG, snapshots and the integration API also on port 8557. Option `camera_http_port`
  (default 80, 0 = off) for systems where another add-on uses port 80 (#1).
- Experimental: answer `getDevInfo` from newer camera firmware (#16).

## 3.0.0

- Rewrite in Go. No Python and no FFmpeg in the image anymore.
- New: RTSP on port 8556 with MJPEG video and PCMA audio, for go2rtc and the Generic Camera integration.
- One camera stream is shared by all viewers. The camera stops sending when nobody watches.
- The data channel restarts by itself when the video stops.
- New web UI with live view and buttons for IR, flip, LED and reboot.
- Option `log_level`.
- Removed: `/dev/CAMERA_ID/stream`, `/go2rtc-stream`, `/browser-stream` and `/audio`. Use the RTSP URL.

## 2.4

- Last Python version.
