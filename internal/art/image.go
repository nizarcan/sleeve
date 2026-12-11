package art

import (
	"bytes"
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

// Prepare validates an image and returns JPEG bytes no wider than maxWidth.
// JPEGs that already fit are passed through untouched.
func Prepare(data []byte, maxWidth, minWidth, quality int) ([]byte, int, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, 0, fmt.Errorf("not an image: %w", err)
	}
	if cfg.Width < minWidth || cfg.Height < minWidth {
		return nil, 0, fmt.Errorf("too small: %dx%d", cfg.Width, cfg.Height)
	}
	if ratio := float64(cfg.Width) / float64(cfg.Height); ratio < 0.5 || ratio > 2 {
		return nil, 0, fmt.Errorf("not cover-shaped: %dx%d", cfg.Width, cfg.Height)
	}
	if format == "jpeg" && (maxWidth <= 0 || cfg.Width <= maxWidth) {
		return data, cfg.Width, nil
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, 0, err
	}
	w, h := cfg.Width, cfg.Height
	if maxWidth > 0 && w > maxWidth {
		h = max(1, h*maxWidth/w)
		w = maxWidth
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Bounds(), &image.Uniform{color.White}, image.Point{}, draw.Src)
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), xdraw.Over, nil)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: quality}); err != nil {
		return nil, 0, err
	}
	return buf.Bytes(), w, nil
}
