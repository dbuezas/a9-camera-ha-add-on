package diag

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// All private values below are made up
func TestRedactString(t *testing.T) {
	for in, want := range map[string]string{
		// query secrets, the UID keeps its start and end
		"/app/api/ApiSysDevices/getDevInfo?devicesCode=5c0015012C00&random=XKVJWJ&token=7b934e6b39": "/app/api/ApiSysDevices/getDevInfo?devicesCode=5c0015****00&random=***&token=***",
		// public IPs go, local ones stay
		"from 203.0.113.7 via 192.168.1.21 and 10.0.0.2": "from <public-ip> via 192.168.1.21 and 10.0.0.2",
		"v6 2001:db8:85a3::8a2e:370:7334 and fe80::1":    "v6 <public-ip> and fe80::1",
		// a MAC keeps the vendor part
		"mac 5c:f2:00:03:6f:96": "mac 5c:f2:00:**:**:**",
		// firmware versions and times stay
		"fw 202509111709 at 15:04:05.000": "fw 202509111709 at 15:04:05.000",
		// JSON inside a log line
		`tcp: {"code":4,"ssid":"MyHome","wifiPwd":1234,"fw":"x"}`: `tcp: {"code":4,"ssid":"***","wifiPwd":***,"fw":"x"}`,
		`got \"pwd\":\"hunter2\"`:                                 `got \"pwd\":\"***\"`,
		// a Go map printed in a log line (#19: a debug line showed the MQTT password)
		`[mqtt] map[client_id:080c0e0847F1 password:"d07894d2a9" protocol:MQTT username:080c0e0847F1 will_payload:{"token":"abc"}]`: `[mqtt] map[client_id:080c0e****F1 password:*** protocol:MQTT username:*** will_payload:{"token":"***"}]`,
		// a password with quotes in it (#19: only the first quote was hidden)
		`packet={"level":4,"password":"\"d0aaaaaaa9\"","protocol":"MQTT"}`: `packet={"level":4,"password":"***","protocol":"MQTT"}`,
		`x {\"pwd\":\"\\\"hunter2\\\"\",\"n\":1}`:                          `x {\"pwd\":\"***\",\"n\":1}`,
		`cut {"token":"abc`: `cut {"token":"***"`,
		// the body of an alert (#19)
		"[a9] alert body=devicesCode=080c0e0847F1&random=ABCDEF&token=0123456789 query=": "[a9] alert body=devicesCode=080c0e****F1&random=***&token=*** query=",
		// a photo in the cloud (#20), also with escaped slashes and in an escaped string
		`{"code":200,"data":{"url":"https://img.example.com/a/b.jpg?Expires=1&Signature=x"}}`: `{"code":200,"data":{"url":"<media ***>"}}`,
		`x {"url":"https:\/\/img.example.com\/b.JPG","n":1}`:                                  `x {"url":"<media ***>","n":1}`,
		`x {\"url\":\"https://img.example.com/b.jpg\",\"n\":1}`:                               `x {\"url\":\"<media ***>\",\"n\":1}`,
		"file=<file ALERTAA.jpg image/jpeg 25000 bytes>":                                      "file=<file ALERTAA.jpg image/jpeg 25000 bytes>",
		// JSON text is redacted by key
		`{"ssid":"MyHome","pwd":"hunter2","uid":"0800c0007889","host":"8.8.8.8"}`: `{"host":"<public-ip>","pwd":"***","ssid":"***","uid":"0800c0****89"}`,
	} {
		require.Equal(t, want, RedactString(in), in)
	}
}

func TestWriter(t *testing.T) {
	var b strings.Builder
	in := "alert \x1b[36mbody=\x1b[0mdevicesCode=080c0e0847F1&random=ABCDEF&token=0123456789 addr=192.168.1.21\n"
	n, err := Writer{&b}.Write([]byte(in))
	require.NoError(t, err)
	require.Equal(t, len(in), n)
	require.Equal(t, "alert \x1b[36mbody=\x1b[0mdevicesCode=080c0e0847F1&random=***&token=*** addr=192.168.1.21\n", b.String())
}

func TestRedactStructure(t *testing.T) {
	ev := Event{Kind: "mqtt", Addr: "192.168.1.21:52432", Data: map[string]any{
		"packet":    "connect",
		"client_id": "0800c0007889",
		"username":  "cam",
		"password":  "s3cret",
		"headers":   map[string]any{"Host": "v720.naxclow.com", "Authorization": "Basic abc"},
		"list":      []any{"token=abc", 42, nil},
	}}
	b, err := json.Marshal(Redact(ev))
	require.NoError(t, err)
	s := string(b)
	for _, secret := range []string{"s3cret", `"cam"`, "Basic abc", "token=abc", "0800c0007889"} {
		require.NotContains(t, s, secret)
	}
	require.Contains(t, s, "v720.naxclow.com")
	require.Contains(t, s, "192.168.1.21:52432")
	require.Contains(t, s, "0800c0****89")
}

func TestRecorder(t *testing.T) {
	r := New()
	_, _ = fmt.Fprint(r, "line 1\nline")
	_, _ = fmt.Fprint(r, " 2\n")
	for i := 0; i < maxEvents+5; i++ {
		r.Add("http", "a", i)
	}
	events, logs := r.Snapshot()
	require.Equal(t, []string{"line 1", "line 2"}, logs)
	require.Len(t, events, maxEvents)
	require.Equal(t, 5, events[0].Data)
}

func TestText(t *testing.T) {
	require.Equal(t, "hello", Text([]byte("hello")))
	require.Equal(t, "hex:0001ff", Text([]byte{0, 1, 255}))
	require.True(t, strings.HasSuffix(Text(make([]byte, maxText+1)), "…(cut)"))
}

// With labels, the same secret has the same number everywhere, and no secret is left
func TestLabels(t *testing.T) {
	l := NewLabels()
	a := l.RedactString(`{"token":"aaa111","random":"RRR"}`)
	b := l.RedactString(`POST /x?token=aaa111&random=RRR`)
	c := l.RedactString(`{"pwd":"\"aaa111\"","ip":"8.8.4.4"}`)
	n := l.hide("aaa111")
	require.Contains(t, a, `"token":"`+n+`"`)
	require.Contains(t, b, "token="+n+"&")
	require.Contains(t, c, `"pwd":"`+n+`"`)
	require.NotContains(t, a+b+c, "aaa111")
	require.NotContains(t, a+b+c, "RRR")
	require.NotContains(t, a+b+c, "8.8.4.4")
}
