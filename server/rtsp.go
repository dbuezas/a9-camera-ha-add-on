package main

import (
	"io"
	"net"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/rtsp"
	"github.com/AlexxIT/go2rtc/pkg/tcp"
	"github.com/dbuezas/a9-camera-ha-add-on/server/internal/hub"
)

func serveRTSP(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go handleRTSP(rtsp.NewServer(conn))
	}
}

func handleRTSP(conn *rtsp.Conn) {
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
		log.Debug().Str("addr", conn.Connection.RemoteAddr).Msg("[rtsp] stop")
	}
	_ = conn.Close()
}
