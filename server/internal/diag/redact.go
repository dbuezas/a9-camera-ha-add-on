package diag

import (
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"regexp"
	"strings"
	"unicode/utf8"
)

const hidden = "***"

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
	reIPv4  = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	reIPv6  = regexp.MustCompile(`[0-9a-fA-F]{0,4}(?::[0-9a-fA-F]{0,4}){2,7}`)
	reMAC   = regexp.MustCompile(`\b(?:[0-9a-fA-F]{2}[:-]){5}[0-9a-fA-F]{2}\b`)
	reUID   = regexp.MustCompile(`\b[0-9a-fA-F]{12}\b`)
)

// Redact returns a copy of v (anything that encodes to JSON) with private data hidden:
// secrets (by key name), public IPs, the end of MAC addresses and the middle of camera UIDs.
// Local IPs stay, they help and are not private.
func Redact(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return hidden
	}
	var g any
	if json.Unmarshal(b, &g) != nil {
		return hidden
	}
	return redactValue(g)
}

func redactValue(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k, x := range v {
			if isSecretKey(k) && x != nil && x != "" {
				v[k] = hidden
			} else {
				v[k] = redactValue(x)
			}
		}
		return v
	case []any:
		for i, x := range v {
			v[i] = redactValue(x)
		}
		return v
	case string:
		return RedactString(v)
	}
	return v
}

// RedactString hides private data in free text: log lines, MQTT payloads, URLs.
// Text that is a JSON object is redacted by key, like Redact.
func RedactString(s string) string {
	if t := strings.TrimSpace(s); strings.HasPrefix(t, "{") && strings.HasSuffix(t, "}") {
		var g any
		if json.Unmarshal([]byte(t), &g) == nil {
			var b strings.Builder
			enc := json.NewEncoder(&b)
			enc.SetEscapeHTML(false)
			_ = enc.Encode(redactValue(g))
			return strings.TrimSuffix(b.String(), "\n")
		}
	}
	s = HideSecrets(s)
	s = reMAC.ReplaceAllStringFunc(s, func(m string) string { return m[:8] + ":**:**:**" })
	s = reIPv4.ReplaceAllStringFunc(s, func(m string) string {
		if isPublic(m) {
			return "<public-ip>"
		}
		return m
	})
	s = reIPv6.ReplaceAllStringFunc(s, func(m string) string {
		if isPublic(m) {
			return "<public-ip>"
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
func HideSecrets(s string) string {
	hide := func(re *regexp.Regexp, quote string) {
		s = re.ReplaceAllStringFunc(s, func(m string) string {
			sub := re.FindStringSubmatch(m)
			if strings.HasPrefix(sub[2], quote) {
				return sub[1] + quote + hidden + quote
			}
			return sub[1] + hidden
		})
	}
	hide(reJSONKey, `"`)
	hide(reJSONKeyEsc, `\"`)
	s = reQuery.ReplaceAllString(s, "$1="+hidden)
	return reField.ReplaceAllString(s, "$1:"+hidden)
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
