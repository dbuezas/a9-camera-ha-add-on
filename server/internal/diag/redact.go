package diag

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const hidden = "***"

// Labels gives each hidden value a number: "***3" is the same value everywhere in one file, so a
// reader sees where a camera repeats a token, but not the token. A nil *Labels only writes "***".
type Labels struct{ n map[string]int }

func NewLabels() *Labels { return &Labels{n: map[string]int{}} }

func (l *Labels) hide(v string) string {
	if l == nil {
		return hidden
	}
	v = strings.Trim(v, `"\\`)
	if l.n[v] == 0 {
		l.n[v] = len(l.n) + 1
	}
	return hidden + strconv.Itoa(l.n[v])
}

func (l *Labels) publicIP(ip string) string {
	if l == nil {
		return "<public-ip>"
	}
	return "<public-ip" + strings.TrimPrefix(l.hide(ip), hidden) + ">"
}

const jsonSecrets = `token|random|pwd|pass|secret|sign|ssid|auth|key|userid|user_id|username|wifi`

// secretKeys: a JSON key, header or query parameter whose name contains one of these
// has its value hidden
var secretKeys = []string{
	"token", "random", "pwd", "pass", "secret", "sign", "ssid", "userid", "user_id",
	"username", "auth", "cookie", "key", "wifi",
}

func isSecretKey(k string) bool {
	k = strings.ToLower(k)
	for _, s := range secretKeys {
		if strings.Contains(k, s) {
			return true
		}
	}
	return false
}

var (
	// "pwd":"x" or "pwd":12 inside a log line. The value may have escaped quotes: some cameras
	// send a password with quotes around it (#19). A cut value has no closing quote.
	reJSONKey = regexp.MustCompile(`(?i)("[a-z_]*(?:` + jsonSecrets + `)[a-z_]*"\s*:\s*)("(?:[^"\\]|\\.)*"?|-?\d+)`)
	// the same in JSON inside a JSON string: \"pwd\":\"x\", where a quote in the value is \\\"
	reJSONKeyEsc = regexp.MustCompile(`(?i)(\\"[a-z_]*(?:` + jsonSecrets + `)[a-z_]*\\"\s*:\s*)(\\"(?:[^"\\]|\\\\(?:\\.|[^"\\]))*(?:\\")?|-?\d+)`)
	reQuery      = regexp.MustCompile(`(?i)\b([a-z_]*(?:token|random|pwd|pass|secret|sign|ssid|auth|key)[a-z_]*)=([^&\s"',;]+)`)
	// password:"x" or token:x, as fmt prints a Go map
	reField = regexp.MustCompile(`(?i)\b([a-z_]*(?:token|random|pwd|pass|secret|sign|ssid|auth|username|wifi)[a-z_]*):(\\?"[^"\\]*\\?"|[^\s\]]+)`)
	// the address or path of a picture or video in the cloud: whoever has it may see the visitor (#20)
	reMedia = regexp.MustCompile(`(?i)[^\s"'=<>]*/[^\s"'<>]*\.(?:jpe?g|png|mp4|avi)\b[^\s"'<>]*`)
	reIPv4  = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	reIPv6  = regexp.MustCompile(`[0-9a-fA-F]{0,4}(?::[0-9a-fA-F]{0,4}){2,7}`)
	reMAC   = regexp.MustCompile(`\b(?:[0-9a-fA-F]{2}[:-]){5}[0-9a-fA-F]{2}\b`)
	reUID   = regexp.MustCompile(`\b[0-9a-fA-F]{12}\b`)
)

// Redact returns a copy of v (anything that encodes to JSON) with private data hidden:
// secrets (by key name), public IPs, the end of MAC addresses and the middle of camera UIDs.
// Local IPs stay, they help and are not private.
func Redact(v any) any { return (*Labels)(nil).Redact(v) }

// Redact is like the function Redact, with labels
func (l *Labels) Redact(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return hidden
	}
	var g any
	if json.Unmarshal(b, &g) != nil {
		return hidden
	}
	return l.redactValue(g)
}

func (l *Labels) redactValue(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k, x := range v {
			if isSecretKey(k) && x != nil && x != "" {
				v[k] = l.hide(fmt.Sprint(x))
			} else {
				v[k] = l.redactValue(x)
			}
		}
		return v
	case []any:
		for i, x := range v {
			v[i] = l.redactValue(x)
		}
		return v
	case string:
		return l.RedactString(v)
	}
	return v
}

// RedactString hides private data in free text: log lines, MQTT payloads, URLs.
// Text that is a JSON object is redacted by key, like Redact.
func RedactString(s string) string { return (*Labels)(nil).RedactString(s) }

// RedactString is like the function RedactString, with labels
func (l *Labels) RedactString(s string) string {
	if t := strings.TrimSpace(s); strings.HasPrefix(t, "{") && strings.HasSuffix(t, "}") {
		var g any
		if json.Unmarshal([]byte(t), &g) == nil {
			var b strings.Builder
			enc := json.NewEncoder(&b)
			enc.SetEscapeHTML(false)
			_ = enc.Encode(l.redactValue(g))
			return strings.TrimSuffix(b.String(), "\n")
		}
	}
	s = l.hideSecrets(s)
	s = reMAC.ReplaceAllStringFunc(s, func(m string) string { return m[:8] + ":**:**:**" })
	s = reIPv4.ReplaceAllStringFunc(s, func(m string) string {
		if isPublic(m) {
			return l.publicIP(m)
		}
		return m
	})
	s = reIPv6.ReplaceAllStringFunc(s, func(m string) string {
		if isPublic(m) {
			return l.publicIP(m)
		}
		return m
	})
	s = reUID.ReplaceAllStringFunc(s, func(m string) string {
		// a camera UID has letters (0800c0007889), a firmware version (202509111709) has none
		if strings.Trim(strings.ToLower(m), "0123456789") == "" {
			return m
		}
		return m[:6] + "****" + m[10:]
	})
	return s
}

// HideSecrets hides tokens, passwords and WiFi names in a log line. Camera IDs and IPs stay.
func HideSecrets(s string) string { return (*Labels)(nil).hideSecrets(s) }

func (l *Labels) hideSecrets(s string) string {
	hide := func(re *regexp.Regexp, quote string) {
		s = re.ReplaceAllStringFunc(s, func(m string) string {
			sub := re.FindStringSubmatch(m)
			if strings.HasPrefix(sub[2], quote) {
				return sub[1] + quote + l.hide(sub[2]) + quote
			}
			return sub[1] + l.hide(sub[2])
		})
	}
	s = reMedia.ReplaceAllStringFunc(s, func(m string) string {
		return "<media " + l.hide(m) + ">" + m[len(strings.TrimRight(m, `\`)):] // a quote after it may be escaped
	})
	hide(reJSONKey, `"`)
	hide(reJSONKeyEsc, `\"`)
	s = reQuery.ReplaceAllStringFunc(s, func(m string) string {
		sub := reQuery.FindStringSubmatch(m)
		return sub[1] + "=" + l.hide(sub[2])
	})
	return reField.ReplaceAllStringFunc(s, func(m string) string {
		sub := reField.FindStringSubmatch(m)
		return sub[1] + ":" + l.hide(sub[2])
	})
}

// Writer hides secrets in each line written to W, so a log copied from the add-on page has none
type Writer struct{ W io.Writer }

func (w Writer) Write(p []byte) (int, error) {
	if _, err := io.WriteString(w.W, HideSecrets(string(p))); err != nil {
		return 0, err
	}
	return len(p), nil
}

func isPublic(s string) bool {
	ip := net.ParseIP(s)
	if ip == nil {
		return false
	}
	return ip.IsGlobalUnicast() && !ip.IsPrivate()
}

func hexString(b []byte) string { return hex.EncodeToString(b) }
func utf8Valid(b []byte) bool   { return utf8.Valid(b) }
