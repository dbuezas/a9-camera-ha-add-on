package a9

import (
	"bytes"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	apiAlert         = "ApiAlertRecord/a9SendAlertV3"
	apiDoorbellAlert = "ApiAlertRecord/v6SendAlertV2"

	// a doorbell sends a photo of about 25 KB with each press (#20)
	maxAPIBody = 1 << 20

	alertTypeRing = "1" // "type" of v6SendAlertV2 when somebody presses the button
)

// Doorbell is what a doorbell reports when it wakes up (#20). It sleeps most of the time and may
// never open the TCP connection of a camera, so it is known by its alerts only.
type Doorbell struct {
	UID       string
	RingAt    time.Time // last button press, zero: none yet
	Photo     []byte    // JPEG of the last alert, nil: none yet
	PhotoAt   time.Time
	BatteryMV int // probably mV, 0: not reported
}

// Doorbell returns the state of a doorbell. ok is false if this UID never sent a doorbell alert.
func (s *Server) Doorbell(uid string) (d Doorbell, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.cams[uid]; c != nil && c.doorbell != nil {
		return *c.doorbell, true
	}
	return d, false
}

// Doorbells returns all doorbells that sent an alert, sorted by UID
func (s *Server) Doorbells() []Doorbell {
	s.mu.Lock()
	var all []Doorbell
	for _, c := range s.cams {
		if c.doorbell != nil {
			all = append(all, *c.doorbell)
		}
	}
	s.mu.Unlock()
	slices.SortFunc(all, func(a, b Doorbell) int { return strings.Compare(a.UID, b.UID) })
	return all
}

// ObserveAPI takes what an API request says about a camera, without an answer. HandleAPI does it by
// itself, this is for the relay to the real cloud.
func (s *Server) ObserveAPI(r *http.Request, body []byte) {
	switch strings.TrimPrefix(r.URL.Path, APIPrefix) {
	case apiAlert:
		s.alert(r, body)
	case apiDoorbellAlert:
		s.doorbellAlert(r, body)
	}
}

// doorbellAlert records a v6SendAlertV2 request
func (s *Server) doorbellAlert(r *http.Request, body []byte) {
	values := map[string]string{}
	var photo []byte
	for _, p := range formParts(r.Header.Get("Content-Type"), body) {
		if p.file == "" {
			values[p.name] = string(p.data)
		} else if bytes.HasPrefix(p.data, []byte{0xFF, 0xD8}) {
			photo = p.data
		}
	}
	uid := values["devicesCode"]
	if uid == "" {
		uid = r.URL.Query().Get("devicesCode")
	}
	s.Log.Info().Str("uid", uid).Str("addr", r.RemoteAddr).Str("type", values["type"]).
		Str("record_type", values["recordType"]).Str("battery", values["battery"]).Int("photo", len(photo)).
		Msg("[a9] doorbell alert")
	c := s.cam(uid)
	if c == nil {
		return
	}

	now := time.Now()
	s.mu.Lock()
	d := Doorbell{UID: uid}
	if c.doorbell != nil {
		d = *c.doorbell
	}
	if values["type"] == alertTypeRing {
		d.RingAt = now
	} else {
		c.alertAt = now // no other type is known yet, maybe motion
	}
	if photo != nil {
		d.Photo, d.PhotoAt = photo, now
	}
	if mv, err := strconv.Atoi(values["battery"]); err == nil {
		d.BatteryMV = mv
	}
	c.doorbell = &d
	s.mu.Unlock()

	if s.OnDoorbell != nil {
		s.OnDoorbell(uid)
	}
}

type formPart struct {
	name, file, ctype string // file is "" for a plain value
	data              []byte
}

// formParts reads a multipart or a URL encoded form. It returns what it could read: a camera may
// leave out the end, or the boundary in the header.
func formParts(contentType string, body []byte) (parts []formPart) {
	typ, params, _ := mime.ParseMediaType(contentType)
	if !strings.HasPrefix(typ, "multipart/") {
		form, _ := url.ParseQuery(string(body))
		for k := range form {
			parts = append(parts, formPart{name: k, data: []byte(form.Get(k))})
		}
		return parts
	}
	boundary := params["boundary"]
	if boundary == "" {
		line, _, _ := bytes.Cut(body, []byte("\n"))
		boundary = strings.TrimPrefix(strings.TrimSpace(string(line)), "--")
	}
	if boundary == "" {
		return nil
	}
	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	for {
		p, err := mr.NextRawPart()
		if err != nil {
			return parts
		}
		b, err := io.ReadAll(p)
		parts = append(parts, formPart{name: p.FormName(), file: p.FileName(), ctype: p.Header.Get("Content-Type"), data: b})
		if err != nil {
			return parts
		}
	}
}

// BodyText is a request body for logs and diagnostics. A file or other binary data, such as the
// photo of a doorbell, is never in it, only its size.
func BodyText(contentType string, body []byte) string {
	if !strings.HasPrefix(strings.ToLower(contentType), "multipart/") {
		return printable(body)
	}
	parts := formParts(contentType, body)
	if len(parts) == 0 && len(body) > 0 {
		return fmt.Sprintf("<multipart, not readable, %d bytes>", len(body))
	}
	var all []string
	for _, p := range parts {
		if p.file != "" {
			all = append(all, fmt.Sprintf("%s=<file %s %s %d bytes>", p.name, p.file, p.ctype, len(p.data)))
		} else {
			all = append(all, p.name+"="+printable(p.data))
		}
	}
	return strings.Join(all, "&")
}

func printable(b []byte) string {
	if !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 {
		return fmt.Sprintf("<binary, %d bytes>", len(b))
	}
	return string(b)
}
