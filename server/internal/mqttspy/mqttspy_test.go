package mqttspy

import (
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func str(s string) []byte { return append([]byte{byte(len(s) >> 8), byte(len(s))}, s...) }

func packet(head byte, parts ...[]byte) []byte {
	var body []byte
	for _, p := range parts {
		body = append(body, p...)
	}
	return append([]byte{head, byte(len(body))}, body...)
}

func TestSpy(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	var mu sync.Mutex
	var recs []map[string]any
	go Serve(ln, zerolog.Nop(), func(_ string, rec map[string]any) {
		mu.Lock()
		recs = append(recs, rec)
		mu.Unlock()
	}, Options{})

	c, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))

	expect := func(want ...byte) {
		t.Helper()
		got := make([]byte, len(want))
		_, err := io.ReadFull(c, got)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}

	// CONNECT 3.1.1, user name and password, keepalive 60
	_, _ = c.Write(packet(0x10, str("MQTT"), []byte{4, 0xC2, 0, 60}, str("0800c0007889"), str("cam"), str("pw")))
	expect(0x20, 2, 0, 0)
	// SUBSCRIBE id 1, two topics
	_, _ = c.Write(packet(0x82, []byte{0, 1}, str("dev/0800c0007889/cmd"), []byte{1}, str("dev/all"), []byte{0}))
	expect(0x90, 4, 0, 1, 0, 0)
	// PUBLISH QoS 1 id 7
	_, _ = c.Write(packet(0x32, str("dev/0800c0007889/up"), []byte{0, 7}, []byte(`{"code":100}`)))
	expect(0x40, 2, 0, 7)
	// PINGREQ
	_, _ = c.Write([]byte{0xC0, 0})
	expect(0xD0, 0)
	_, _ = c.Write([]byte{0xE0, 0})

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(recs) == 6
	}, 2*time.Second, 10*time.Millisecond)

	require.Equal(t, "tcp-open", recs[0]["packet"])
	require.Equal(t, map[string]any{
		"packet": "connect", "protocol": "MQTT", "level": byte(4), "clean_session": true,
		"keepalive": uint16(60), "client_id": "0800c0007889", "username": "cam", "password": "pw",
	}, recs[1])
	require.Equal(t, []string{"dev/0800c0007889/cmd", "dev/all"}, recs[2]["topics"])
	require.Equal(t, `{"code":100}`, recs[3]["payload"])
	require.Equal(t, "dev/0800c0007889/up", recs[3]["topic"])
	require.Equal(t, "ping", recs[4]["packet"])
	require.Equal(t, "disconnect", recs[5]["packet"])
}

func TestMQTT5Connect(t *testing.T) {
	level := byte(0)
	body := append(append(str("MQTT"), 5, 0x02, 0, 30, 0), str("cam1")...) // no properties
	rec, reply := parse(typeConnect, 0, body, &level)
	require.Equal(t, "cam1", rec["client_id"])
	require.Nil(t, rec["error"])
	require.Equal(t, []byte{0x20, 3, 0, 0, 0}, reply)
}

func TestReply(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	long := make([]byte, 200) // the length needs two bytes
	go Serve(ln, zerolog.Nop(), func(string, map[string]any) {}, Options{Reply: func(e Event) []Message {
		if e.Topic == "other" || e.ClientID != "cam" || e.Local == nil {
			return nil
		}
		return []Message{{"sub", long}}
	}})
	c, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = c.Write(packet(0x10, str("MQTT"), []byte{4, 2, 0, 60}, str("cam")))
	_, err = io.ReadFull(c, make([]byte, 4))
	require.NoError(t, err)
	_, _ = c.Write(packet(0x30, str("other"), []byte("x")))
	_, _ = c.Write(packet(0x30, str("up"), []byte("x")))
	got := make([]byte, 3+5+200)
	_, err = io.ReadFull(c, got)
	require.NoError(t, err)
	want := append([]byte{0x30, 0xCD, 0x01, 0, 3, 's', 'u', 'b'}, long...)
	require.Equal(t, want, got)

	_, _ = c.Write([]byte{0xC0, 0}) // a ping: the pong, then the message
	_, err = io.ReadFull(c, make([]byte, 2))
	require.NoError(t, err)
	_, err = io.ReadFull(c, got)
	require.NoError(t, err)
	require.Equal(t, want, got)
}
