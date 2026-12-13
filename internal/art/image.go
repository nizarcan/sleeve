package art

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"

	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const maxImagePixels = 50_000_000

// ErrInvalidImage is wrapped on candidate images rejected due to format,
// dimensions, aspect ratio, or corruption (distinct from transport failures).
var ErrInvalidImage = errors.New("invalid image")

type opaquer interface {
	Opaque() bool
}

// Prepare validates an image and returns JPEG bytes whose longest edge is no
// larger than maxWidth. Valid JPEGs that already fit are passed through untouched.
func Prepare(data []byte, maxWidth, minWidth, quality int) ([]byte, int, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %v", ErrInvalidImage, err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, 0, fmt.Errorf("%w: empty dimensions %dx%d", ErrInvalidImage, cfg.Width, cfg.Height)
	}
	if int64(cfg.Width)*int64(cfg.Height) > maxImagePixels {
		return nil, 0, fmt.Errorf("%w: too many pixels (%dx%d)", ErrInvalidImage, cfg.Width, cfg.Height)
	}
	if cfg.Width < minWidth || cfg.Height < minWidth {
		return nil, 0, fmt.Errorf("%w: too small: %dx%d", ErrInvalidImage, cfg.Width, cfg.Height)
	}
	if ratio := float64(cfg.Width) / float64(cfg.Height); ratio < 0.5 || ratio > 2 {
		return nil, 0, fmt.Errorf("%w: not cover-shaped: %dx%d", ErrInvalidImage, cfg.Width, cfg.Height)
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, 0, fmt.Errorf("%w: decode: %v", ErrInvalidImage, err)
	}
	fits := maxWidth <= 0 || (cfg.Width <= maxWidth && cfg.Height <= maxWidth)
	if format == "jpeg" && fits {
		return data, cfg.Width, nil
	}
	w, h := cfg.Width, cfg.Height
	if maxWidth > 0 && (w > maxWidth || h > maxWidth) {
		if w >= h {
			h = max(1, h*maxWidth/w)
			w = maxWidth
		} else {
			w = max(1, w*maxWidth/h)
			h = maxWidth
		}
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	op := xdraw.Over
	if o, ok := src.(opaquer); ok && o.Opaque() {
		op = xdraw.Src
	} else {
		draw.Draw(dst, dst.Bounds(), &image.Uniform{color.White}, image.Point{}, draw.Src)
	}
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), op, nil)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: quality}); err != nil {
		return nil, 0, err
	}
	return buf.Bytes(), w, nil
}
