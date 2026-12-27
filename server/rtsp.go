package main

import (
	"io"
	"net"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/rtsp"
	"github.com/AlexxIT/go2rtc/pkg/tcp"
	"github.com/dbuezas/a9-camera-ha-add-on/server/internal/hub"
	"github.com/dbuezas/a9-camera-ha-add-on/server/internal/picture"
)

func serveRTSP(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go handleRTSP(&rtspConn{Conn: rtsp.NewServer(conn)})
	}
}

func handleRTSP(conn *rtspConn) {
	var stream *hub.Stream

	conn.Listen(func(msg any) {
		if req, ok := msg.(*tcp.Request); ok {
			// a player that shows black: which one, and what did it ask for
			log.Debug().Str("addr", conn.Connection.RemoteAddr).Str("client", req.Header.Get("User-Agent")).
				Str("transport", req.Header.Get("Transport")).Msgf("[rtsp] %s", req.Method)
		}
		if msg != rtsp.MethodDescribe || len(conn.URL.Path) < 2 {
			return
		}
		name := conn.URL.Path[1:]
		conn.SessionName = "a9-cam"
		conn.Medias = []*core.Media{
			{Kind: core.KindVideo, Direction: core.DirectionSendonly, Codecs: []*core.Codec{{Name: core.CodecJPEG}}},
			{Kind: core.KindAudio, Direction: core.DirectionSendonly, Codecs: []*core.Codec{{Name: core.CodecPCMA}}},
		}
		s := streams.Get(name)
		if err := s.AddConsumer(conn); err != nil {
			log.Debug().Err(err).Str("uid", name).Msg("[rtsp]")
			return
		}
		stream = s
		log.Debug().Str("uid", name).Str("addr", conn.Connection.RemoteAddr).Msg("[rtsp] start")
	})

	if err := conn.Accept(); err != nil {
		if err != io.EOF {
			log.Debug().Err(err).Msg("[rtsp] accept")
		}
	} else if stream != nil {
		_ = conn.Handle()
	}

	if stream != nil {
		stream.RemoveConsumer(conn)
		log.Debug().Str("addr", conn.Connection.RemoteAddr).Int("sent", conn.Send).Msg("[rtsp] stop")
	}
	_ = conn.Close()
}

// rtspConn is an RTSP client that gets grayscale frames as color ones, see picture.ToColor
type rtspConn struct {
	*rtsp.Conn
	filters []*core.Sender
}

func (c *rtspConn) AddTrack(media *core.Media, codec *core.Codec, track *core.Receiver) error {
	if track.Codec.Name != core.CodecJPEG {
		return c.Conn.AddTrack(media, codec, track)
	}
	fixed := core.NewReceiver(media, track.Codec)
	if err := c.Conn.AddTrack(media, codec, fixed); err != nil {
		return err
	}
	filter := core.NewSender(media, track.Codec) // has its own goroutine, so the camera is not held up
	filter.Handler = func(p *core.Packet) {
		clone := *p
		clone.Payload = picture.ToColor(p.Payload)
		fixed.Input(&clone)
	}
	filter.HandleRTP(track)
	c.filters = append(c.filters, filter)
	return nil
}

func (c *rtspConn) Stop() error {
	for _, f := range c.filters {
		f.Close()
		f.Wait() // nothing more goes to the tracks that close next
	}
	return c.Conn.Stop()
}
