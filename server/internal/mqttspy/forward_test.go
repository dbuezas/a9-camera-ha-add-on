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

// Clients that are not cameras go to the other broker as they are and are not recorded.
// Cameras stay here.
func TestForward(t *testing.T) {
	other, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer other.Close()
	got := make(chan []byte, 1)
	go func() {
		c, err := other.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		buf := make([]byte, 64)
		n, _ := io.ReadAtLeast(c, buf, 1)
		got <- buf[:n]
		_, _ = c.Write([]byte{0x20, 2, 0, 5}) // CONNACK "not authorised", from the other broker
	}()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	var mu sync.Mutex
	var recs []map[string]any
	fwd := Options{Forward: other.Addr().String(), IsCamera: func(id, _ string) bool { return id == "080c0e0847F1" }}
	go Serve(ln, zerolog.Nop(), func(_ string, rec map[string]any) {
		mu.Lock()
		recs = append(recs, rec)
		mu.Unlock()
	}, fwd)

	connect := func(id string) []byte {
		c, err := net.Dial("tcp", ln.Addr().String())
		require.NoError(t, err)
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		_, _ = c.Write(packet(0x10, str("MQTT"), []byte{4, 0x02, 0, 10}, str(id)))
		ack := make([]byte, 4)
		_, err = io.ReadFull(c, ack)
		require.NoError(t, err)
		return ack
	}

	// zigbee2mqtt goes to Mosquitto and gets its answer
	require.Equal(t, []byte{0x20, 2, 0, 5}, connect("zigbee2mqtt"))
	require.Equal(t, packet(0x10, str("MQTT"), []byte{4, 0x02, 0, 10}, str("zigbee2mqtt")), <-got)
	// the camera is accepted here
	require.Equal(t, []byte{0x20, 2, 0, 0}, connect("080c0e0847F1"))

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(recs) >= 2
	}, 2*time.Second, 10*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	for _, r := range recs {
		require.NotEqual(t, "zigbee2mqtt", r["client_id"])
	}
	require.Equal(t, "080c0e0847F1", recs[1]["client_id"])
}

// A Naxclow will topic marks a camera even when its UID is not known yet
func TestIsCameraByWill(t *testing.T) {
	require.True(t, isCamera(Options{}, map[string]any{"client_id": "x", "will_topic": "Naxclow/P2P/Users/Device/Status"}))
	require.False(t, isCamera(Options{}, map[string]any{"client_id": "x"}))
}

func TestOnPublish(t *testing.T) {
	var topic, payload string
	opt := Options{OnPublish: func(tp string, p []byte) { topic, payload = tp, string(p) }}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	go Serve(ln, zerolog.Nop(), func(string, map[string]any) {}, opt)
	c, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer c.Close()
	_, _ = c.Write(packet(0x10, str("MQTT"), []byte{4, 0x02, 0, 10}, str("080c0e0847F1")))
	// QoS 1, so the payload comes after a packet id
	_, _ = c.Write(packet(0x32, str("Naxclow/P2P/Users/Device/Info"), []byte{0, 9}, []byte(`{"devPower":80}`)))
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	ack := make([]byte, 8)
	_, err = io.ReadFull(c, ack) // CONNACK and PUBACK
	require.NoError(t, err)
	require.Equal(t, "Naxclow/P2P/Users/Device/Info", topic)
	require.Equal(t, `{"devPower":80}`, payload)
}
