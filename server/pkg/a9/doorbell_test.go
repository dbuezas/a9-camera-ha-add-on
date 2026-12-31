package a9_test

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/dbuezas/a9-camera-ha-add-on/server/pkg/a9"
	"github.com/stretchr/testify/require"
)

const (
	bellUID = "1e2023ABCD8E"
	bellURL = "/app/api/ApiAlertRecord/v6SendAlertV2"
)

var bellPhoto = append([]byte{0xFF, 0xD8, 0xFF, 0xE0, 0}, bytes.Repeat([]byte("PHOTO"), 20000)...) // 100 KB

// press builds the request of a doorbell as in #20
func press(t *testing.T, typ string) (contentType string, body []byte) {
	t.Helper()
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	for _, kv := range [][2]string{
		{"devicesCode", bellUID}, {"recordType", "alert"}, {"type", typ},
		{"random", "ABCDEF"}, {"token", "0123456789"}, {"battery", "3984"},
	} {
		require.NoError(t, w.WriteField(kv[0], kv[1]))
	}
	p, err := w.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="file"; filename="ALERTAA.jpg"`}, "Content-Type": {"image/jpeg"},
	})
	require.NoError(t, err)
	_, _ = p.Write(bellPhoto)
	require.NoError(t, w.Close())
	return w.FormDataContentType(), b.Bytes()
}

func TestDoorbell(t *testing.T) {
	srv := a9.NewServer()
	var rings []string
	var traces []map[string]any
	srv.OnDoorbell = func(uid string) { rings = append(rings, uid) }
	srv.OnTrace = func(_, _ string, d map[string]any) { traces = append(traces, d) }
	ts := httptest.NewServer(http.HandlerFunc(srv.HandleAPI))
	defer ts.Close()

	ct, body := press(t, "1")
	for name, c := range map[string]struct {
		ct   string
		body []byte
	}{
		"complete":              {ct, body},
		"no boundary in header": {"multipart/form-data", body},
	} {
		rings = nil
		res, err := http.Post(ts.URL+bellURL, c.ct, bytes.NewReader(c.body))
		require.NoError(t, err, name)
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		require.Equal(t, 200, res.StatusCode, name)
		require.Equal(t, `{"code":200,"message":"OK","data":null}`, string(b), name)
		require.Equal(t, []string{bellUID}, rings, name)

		d, ok := srv.Doorbell(bellUID)
		require.True(t, ok, name)
		require.WithinDuration(t, time.Now(), d.RingAt, 2*time.Second, name)
		require.Equal(t, bellPhoto, d.Photo, name)
		require.Equal(t, 3984, d.BatteryMV, name)
	}
	require.Len(t, srv.Doorbells(), 1)

	// the photo is not in the diagnostics
	text := traces[0]["body"].(string)
	require.NotContains(t, text, "PHOTO")
	require.Contains(t, text, "type=1&")
	require.Contains(t, text, "file=<file ALERTAA.jpg image/jpeg 100005 bytes>")

	// another type is not a button press
	before, _ := srv.Doorbell(bellUID)
	ct, body = press(t, "2")
	r := httptest.NewRequest("POST", bellURL, nil)
	r.Header.Set("Content-Type", ct)
	srv.ObserveAPI(r, body)
	after, _ := srv.Doorbell(bellUID)
	require.Equal(t, before.RingAt, after.RingAt)
	require.True(t, after.PhotoAt.After(before.PhotoAt))
}

func TestBodyText(t *testing.T) {
	require.Equal(t, "a=1&b=2", a9.BodyText("application/x-www-form-urlencoded", []byte("a=1&b=2")))
	require.Equal(t, "<binary, 4 bytes>", a9.BodyText("", []byte{0xFF, 0xD8, 0, 1}))
	require.True(t, strings.HasPrefix(a9.BodyText("multipart/form-data", []byte("--")), "<multipart, not readable"))
}
