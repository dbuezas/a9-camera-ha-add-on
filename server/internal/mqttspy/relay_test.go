package mqttspy

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

// The relay passes packets both ways as they are and records the ones from the cloud too
func TestRelay(t *testing.T) {
	// the "real" broker: accepts, then publishes a command to the camera
	cloudLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer cloudLn.Close()
	cmd := packet(0x30, str("Naxclow/P2P/Users/Device/sub/5c000e001D88"), []byte(`{"code":202,"IrLed":1}`))
	go func() {
		c, err := cloudLn.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		buf := make([]byte, 256)
		_, _ = c.Read(buf) // CONNECT
		_, _ = c.Write([]byte{0x20, 2, 0, 0})
		_, _ = c.Write(cmd)
		_, _ = io.Copy(io.Discard, c)
	}()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	var mu sync.Mutex
	var recs []map[string]any
	var d net.Dialer
	go Relay(ln, cloudLn.Addr().String(), d.DialContext, zerolog.Nop(), func(_ string, rec map[string]any) {
		mu.Lock()
		recs = append(recs, rec)
		mu.Unlock()
	})

	c, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = c.Write(packet(0x10, str("MQTT"), []byte{4, 0x02, 0, 10}, str("5c000e001D88")))
	got := make([]byte, 4+len(cmd))
	_, err = io.ReadFull(c, got)
	require.NoError(t, err)
	require.Equal(t, append([]byte{0x20, 2, 0, 0}, cmd...), got)

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(recs) == 4
	}, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, "tcp-open", recs[0]["packet"])
	require.Equal(t, "connect", recs[1]["packet"])
	require.Equal(t, map[string]any{"packet": "connack", "body": "hex:0000", "from": "cloud"}, recs[2])
	require.Equal(t, "cloud", recs[3]["from"])
	require.Equal(t, `{"code":202,"IrLed":1}`, recs[3]["payload"])
}

func TestRelayNoUpstream(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	recs := make(chan map[string]any, 4)
	fail := func(context.Context, string, string) (net.Conn, error) { return nil, &net.AddrError{Err: "no"} }
	go Relay(ln, "x:1883", fail, zerolog.Nop(), func(_ string, rec map[string]any) { recs <- rec })
	c, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer c.Close()
	require.Equal(t, "tcp-open", (<-recs)["packet"])
	require.Equal(t, "error", (<-recs)["packet"])
}
