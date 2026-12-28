package picture

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"testing"

	"github.com/stretchr/testify/require"
)

func gradient(gray bool) []byte {
	r := image.Rect(0, 0, 320, 240)
	c, g := image.NewRGBA(r), image.NewGray(r)
	for y := range 240 {
		for x := range 320 {
			c.Set(x, y, color.RGBA{R: uint8(x * 3 / 4), G: 40, B: uint8(y), A: 255})
			g.SetGray(x, y, color.Gray{Y: uint8(x * 3 / 4)})
		}
	}
	var img image.Image = c
	if gray {
		img = g
	}
	var b bytes.Buffer
	_ = jpeg.Encode(&b, img, nil)
	return b.Bytes()
}

func TestDescribe(t *testing.T) {
	d := Describe(gradient(true))
	require.Equal(t, 1, d["components"])
	require.Equal(t, 320, d["width"])
	require.EqualValues(t, 0, d["color"])
	require.InDelta(t, 119, d["brightness"], 3)
	d = Describe(gradient(false))
	require.Equal(t, 3, d["components"])
	require.Greater(t, d["color"], 10.0)
	b, _ := json.Marshal(d)
	require.Less(t, len(b), 600, "facts only, no picture")
	require.Contains(t, Describe([]byte{0xFF, 0xD8, 0xFF, 0xD9})["decode_error"], "")
}
