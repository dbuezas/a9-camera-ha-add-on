// Package picture looks at the JPEG frames of the cameras. Newer firmware sends some of them in
// grayscale, and it is easier to see that in a diagnostics file than to ask for a picture (#18).
package picture

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"image"
	"image/jpeg"
)

// IsGray tells if a JPEG has only one component (brightness, no color)
func IsGray(b []byte) bool {
	gray := false
	segments(b, func(marker byte, body []byte) {
		if isSOF(marker) && len(body) >= 6 {
			gray = body[5] == 1
		}
	})
	return gray
}

// ToColor makes a normal color JPEG of a grayscale one, the picture looks the same. RTP (RFC 2435)
// has no grayscale, and go2rtc sends such a frame with a wrong header: players show black.
// Other frames come back as they are.
func ToColor(b []byte) []byte {
	if !IsGray(b) {
		return b
	}
	img, err := jpeg.Decode(bytes.NewReader(b))
	if err != nil {
		return b
	}
	g, ok := img.(*image.Gray)
	if !ok {
		return b
	}
	c := image.NewYCbCr(g.Rect, image.YCbCrSubsampleRatio420)
	for y := range g.Rect.Dy() {
		copy(c.Y[y*c.YStride:][:g.Rect.Dx()], g.Pix[y*g.Stride:])
	}
	for i := range c.Cb {
		c.Cb[i], c.Cr[i] = 128, 128
	}
	var out bytes.Buffer
	if jpeg.Encode(&out, c, &jpeg.Options{Quality: 90}) != nil {
		return b
	}
	return out.Bytes()
}

// Describe returns facts about a JPEG for the diagnostics file: its structure, how bright and how
// colorful it is. Never the picture.
func Describe(b []byte) map[string]any {
	out := map[string]any{"size": len(b)}
	var list []string
	segments(b, func(marker byte, body []byte) {
		s := fmt.Sprintf("%02X:%d", marker, len(body))
		switch {
		case isSOF(marker) && len(body) >= 6:
			out["height"], out["width"] = int(body[1])<<8|int(body[2]), int(body[3])<<8|int(body[4])
			out["components"] = int(body[5])
			s += "=" + hex.EncodeToString(body)
		case marker >= 0xE0 && marker <= 0xEF: // APPn: which program made it
			s += "=" + hex.EncodeToString(body[:min(len(body), 16)])
		}
		list = append(list, s)
	})
	out["segments"] = list
	img, err := jpeg.Decode(bytes.NewReader(b))
	if err != nil {
		out["decode_error"] = err.Error()
		return out
	}
	switch m := img.(type) {
	case *image.Gray:
		out["brightness"], _ = stats(m.Pix, 0)
		out["color"] = 0
	case *image.YCbCr:
		out["brightness"], _ = stats(m.Y, 0)
		_, cb := stats(m.Cb, 128)
		_, cr := stats(m.Cr, 128)
		out["color"] = cb + cr // 0: black and white
	}
	return out
}

// stats returns the mean, and the mean distance to center, with one decimal
func stats(p []byte, center int) (mean, dist float64) {
	sum, d := 0, 0
	for _, v := range p {
		sum += int(v)
		d += max(int(v)-center, center-int(v))
	}
	n := max(len(p), 1)
	return float64(sum*10/n) / 10, float64(d*10/n) / 10
}

// segments calls f for each segment up to the picture data
func segments(b []byte, f func(marker byte, body []byte)) {
	for i := 2; i+4 <= len(b) && b[i] == 0xFF; {
		marker := b[i+1]
		if marker == 0xFF { // fill byte
			i++
			continue
		}
		n := int(b[i+2])<<8 | int(b[i+3])
		if n < 2 || i+2+n > len(b) {
			return
		}
		f(marker, b[i+4:i+2+n])
		if marker == 0xDA {
			return
		}
		i += 2 + n
	}
}

func isSOF(m byte) bool { return m >= 0xC0 && m <= 0xCF && m != 0xC4 && m != 0xC8 && m != 0xCC }
