# A9 Camera fake server

This add-on pretends to be the cloud server of the cheap A9 / V720 "Naxclow" mini cameras.
The cameras connect to it instead of China, and it serves their video and audio on your network.

## Setup

1. Connect the camera to your WiFi (with the V720 app, or see https://github.com/intx82/a9-v720).
2. Point `*.naxclow.com` to the IP of your Home Assistant machine.
   With the AdGuard add-on: Filters → DNS rewrites → `*.naxclow.com` → your HA IP.
   Do the same for `*.naxclow.com.cn`: newer firmware uses it, for example for firmware updates.
   Your router must give AdGuard as the DNS server to the cameras.
3. Install and start this add-on.
4. Restart the cameras, or wait. After a server restart a camera can take up to about 10 minutes to
   come back.
5. Open the add-on web UI. Each connected camera shows up with its ID and URLs.
6. Optional but recommended: install the **A9 Camera** integration from HACS (same repository) and
   restart Home Assistant. It finds this add-on by itself and adds each camera as a device with a live
   camera, switches and sensors.

## Streams

Replace `CAMERA_ID` with the ID shown in the web UI (for example `0800c0035826`).

| What | URL |
| --- | --- |
| RTSP, MJPEG video + PCMA audio | `rtsp://HA_IP:8556/CAMERA_ID` |
| MJPEG over HTTP | `http://HA_IP:8557/dev/CAMERA_ID/live` |
| JPEG snapshot | `http://HA_IP:8557/dev/CAMERA_ID/snapshot` (add `?max_age=60` to reuse a recent frame) |
| Camera list (JSON) | `http://HA_IP:8557/dev/list` |

The camera only sends video while someone watches. All viewers of one camera share one stream.

### go2rtc / WebRTC card

Browsers need H.264 for WebRTC, so let go2rtc convert the video:

```yaml
streams:
  a9_camera: ffmpeg:rtsp://127.0.0.1:8556/CAMERA_ID#video=h264#audio=copy
```

### Generic Camera integration

- Stream source: `rtsp://127.0.0.1:8556/CAMERA_ID`
- Still image: `http://127.0.0.1/dev/CAMERA_ID/snapshot`

## Commands

`http://HA_IP/dev/CAMERA_ID/cmd?code=...` sends a command to the camera. The web UI has buttons for these:

| Command | URL query |
| --- | --- |
| Infrared on / off | `code=202&IrLed=1` / `code=202&IrLed=0` |
| Flip image | `code=216&mirrorFlip=4` / `code=216&mirrorFlip=0` |
| Status LED on / off | `code=210&instLed=1` / `code=210&instLed=0` |
| Reboot | `code=299&reboot=1` |

## Upgrading from version 2.x

Version 3 is a rewrite in Go. It does not use Python or FFmpeg anymore.

- `/dev/CAMERA_ID/live`, `/snapshot`, `/cmd` and `/dev/list` work as before.
- `/dev/CAMERA_ID/go2rtc-stream`, `/stream`, `/browser-stream` and `/audio` are gone (they needed FFmpeg).
  Use the RTSP URL instead, see the go2rtc example above.

## Options

| Option | Default | What it does |
| --- | --- | --- |
| `log_level` | `info` | `debug` shows every camera message and stream statistics |
| `camera_http_port` | `80` | Port for the cameras' cloud calls. They always call port 80, so only change it if another add-on uses port 80 and forwards `/app/api/` to this add-on (port 8557). `0` turns it off. |
| `mqtt_broker` | `false` | Turns on the MQTT broker on port 1883 that cameras with newer firmware need. See [MQTT](#mqtt). |
| `cloud_relay` | `false` | Only in this test build (#20). The cameras talk to the real Naxclow cloud through the add-on, and the diagnostics file has what both sides say, without pictures. There is no local video in this mode. |
| `mqtt_port` | `1883` | Only in this test build. Another port for the broker or the relay, if Mosquitto uses 1883 and your router can redirect the port. |
| `mqtt_upstream` | `v720.p2p.naxclow.com:1883` | Only in this test build. The real MQTT broker for `cloud_relay`. |
| `mqtt_forward` | | Where MQTT clients that are not cameras go, for example `127.0.0.1:1885`. Turns the broker on too. See [MQTT](#mqtt). |

## MQTT

Some cameras with newer firmware (2025 and later) connect to an MQTT broker on port 1883. Without
one they restart about every 50 seconds, or never show up in this add-on, because they get the address
of their video server by MQTT (firmware `202506101423`). This add-on has its own small broker for them.
It is off by default, because Mosquitto uses the same port.

The firmware `202506101423` needs about 6 seconds after each stream before it can start a new one, so
the picture may take that long when you open it again.

**Without the Mosquitto add-on:** turn on `mqtt_broker` and restart this add-on.

**With the Mosquitto add-on:** the cameras do not log in, so Mosquitto refuses them. Both can share the port:

1. In the Mosquitto add-on, Configuration → Network, change port `1883/tcp` to `1885`, and restart it.
   Home Assistant itself is not affected: it talks to Mosquitto inside Home Assistant on port 1883.
2. In this add-on, set `mqtt_forward` to `127.0.0.1:1885`, and restart it. This also turns the broker on.

Now this add-on answers the cameras, and every other MQTT client that connects to port 1883 goes on
to Mosquitto as before. Their traffic is not recorded.

## Audio

Each camera has an **Audio** switch in the integration. Off asks the camera for video only, so its
microphone audio never leaves the camera. The setting is kept when the add-on restarts.

## Ports

The add-on uses the host network:

| Port | What |
| --- | --- |
| 80 | Cloud calls of the cameras (see `camera_http_port`) |
| 6123 TCP + UDP | Camera connection |
| 1883 | MQTT broker for the cameras, only when it is turned on (see [MQTT](#mqtt)) |
| 8556 | RTSP |
| 8557 | Web UI, MJPEG, snapshots, integration API |

## Reconnecting

After the add-on restarts, cameras come back by themselves. Some firmware versions wait about 8 minutes
before they retry. Restarting the camera brings it back at once.

## A camera restarts after each motion alert

If a camera goes offline about 30 seconds after each motion alert and then comes back, take its SD card
out. On one camera with firmware `202603171457` this stopped the restarts, and most recordings on the
card were empty files (#19).

## Credits

Camera protocol reverse engineered by https://github.com/intx82/a9-v720.
The stream code uses parts of [go2rtc](https://github.com/AlexxIT/go2rtc).
