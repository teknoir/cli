package desktop

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
)

// ComputeScale returns the downscale factor s <= 1.0 needed so a display of width w
// fits within maxWidth (default MaxScreenshotWidth). For w <= maxWidth, s == 1.0.
func ComputeScale(w, h, maxWidth int) (scale float64, outW, outH int) {
	if maxWidth <= 0 {
		maxWidth = MaxScreenshotWidth
	}
	if w <= 0 || h <= 0 {
		return 1.0, w, h
	}
	if w <= maxWidth {
		return 1.0, w, h
	}
	scale = float64(maxWidth) / float64(w)
	outW = maxWidth
	outH = max(1, int(math.Round(float64(h)*scale)))
	return scale, outW, outH
}

// MapCoord maps a coordinate from model screenshot space back to native display pixels,
// clamped to [0, nativeW-1] x [0, nativeH-1].
func MapCoord(x, y int, scale float64, nativeW, nativeH int) (int, int) {
	if scale <= 0 || scale > 1.0 {
		scale = 1.0
	}
	nx := int(math.Round(float64(x) / scale))
	ny := int(math.Round(float64(y) / scale))
	if nativeW > 0 {
		nx = min(max(nx, 0), nativeW-1)
	}
	if nativeH > 0 {
		ny = min(max(ny, 0), nativeH-1)
	}
	return nx, ny
}

// MapCropCoord maps a scaled crop rectangle bound into native [0, nativeMax]
// inclusive so crops reaching the right/bottom edge keep the last pixel column/row.
func MapCropCoord(x, y int, scale float64, nativeW, nativeH int) (int, int) {
	if scale <= 0 || scale >= 1.0 {
		nx, ny := x, y
		if nativeW > 0 {
			nx = min(max(nx, 0), nativeW)
		}
		if nativeH > 0 {
			ny = min(max(ny, 0), nativeH)
		}
		return nx, ny
	}
	nx := int(math.Round(float64(x) / scale))
	ny := int(math.Round(float64(y) / scale))
	if nativeW > 0 {
		nx = min(max(nx, 0), nativeW)
	}
	if nativeH > 0 {
		ny = min(max(ny, 0), nativeH)
	}
	return nx, ny
}

// ScaleImageToFactor scales src by an explicit factor in (0, 1]. If factor >= 1, src is returned unchanged.
func ScaleImageToFactor(src image.Image, factor float64) (image.Image, float64) {
	if factor <= 0 || factor >= 1.0 {
		return src, 1.0
	}
	b := src.Bounds()
	targetW := max(int(math.Round(float64(b.Dx())*factor)), 1)
	return ScaleImage(src, targetW)
}

// ScaleImage downscales src to fit within maxWidth using bilinear interpolation.
// If src already fits, src is returned unchanged with scale=1.0.
func ScaleImage(src image.Image, maxWidth int) (dst image.Image, scale float64) {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	scale, outW, outH := ComputeScale(w, h, maxWidth)
	if outW == w && outH == h {
		return src, 1.0
	}
	rgba := image.NewRGBA(image.Rect(0, 0, outW, outH))
	xRatio := float64(w) / float64(outW)
	yRatio := float64(h) / float64(outH)

	for dy := 0; dy < outH; dy++ {
		sy := (float64(dy)+0.5)*yRatio - 0.5
		y0 := int(math.Floor(sy))
		y1 := y0 + 1
		fy := sy - float64(y0)
		y0 = clampInt(y0, 0, h-1)
		y1 = clampInt(y1, 0, h-1)

		for dx := 0; dx < outW; dx++ {
			sx := (float64(dx)+0.5)*xRatio - 0.5
			x0 := int(math.Floor(sx))
			x1 := x0 + 1
			fx := sx - float64(x0)
			x0 = clampInt(x0, 0, w-1)
			x1 = clampInt(x1, 0, w-1)

			c00 := rgbaAt(src, b.Min.X+x0, b.Min.Y+y0)
			c10 := rgbaAt(src, b.Min.X+x1, b.Min.Y+y0)
			c01 := rgbaAt(src, b.Min.X+x0, b.Min.Y+y1)
			c11 := rgbaAt(src, b.Min.X+x1, b.Min.Y+y1)

			rgba.SetRGBA(dx, dy, color.RGBA{
				R: bilerpByte(c00.R, c10.R, c01.R, c11.R, fx, fy),
				G: bilerpByte(c00.G, c10.G, c01.G, c11.G, fx, fy),
				B: bilerpByte(c00.B, c10.B, c01.B, c11.B, fx, fy),
				A: 0xff,
			})
		}
	}
	return rgba, scale
}

// CropImage crops src to [x0, y0, x1, y1] (clamped to src bounds).
func CropImage(src image.Image, x0, y0, x1, y1 int) (image.Image, error) {
	b := src.Bounds()
	if x0 > x1 {
		x0, x1 = x1, x0
	}
	if y0 > y1 {
		y0, y1 = y1, y0
	}
	cx0 := clampInt(b.Min.X+x0, b.Min.X, b.Max.X)
	cy0 := clampInt(b.Min.Y+y0, b.Min.Y, b.Max.Y)
	cx1 := clampInt(b.Min.X+x1, b.Min.X, b.Max.X)
	cy1 := clampInt(b.Min.Y+y1, b.Min.Y, b.Max.Y)
	w, h := cx1-cx0, cy1-cy0
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("crop region [%d,%d,%d,%d] is empty", x0, y0, x1, y1)
	}
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			out.SetRGBA(x, y, rgbaAt(src, cx0+x, cy0+y))
		}
	}
	return out, nil
}

// EncodeScreenshot encodes img as PNG, switching to JPEG quality 85 if the PNG exceeds
// PNGToJPEGThreshold (800 KB) per design §8.2.
func EncodeScreenshot(img image.Image) (raw []byte, mediaType string, err error) {
	var pngBuf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&pngBuf, img); err != nil {
		return nil, "", fmt.Errorf("encode png: %w", err)
	}
	if pngBuf.Len() <= PNGToJPEGThreshold {
		return pngBuf.Bytes(), "image/png", nil
	}
	var jpgBuf bytes.Buffer
	if err := jpeg.Encode(&jpgBuf, img, &jpeg.Options{Quality: 85}); err != nil {
		return pngBuf.Bytes(), "image/png", nil
	}
	if jpgBuf.Len() < pngBuf.Len() {
		return jpgBuf.Bytes(), "image/jpeg", nil
	}
	return pngBuf.Bytes(), "image/png", nil
}

// EncodeScreenshotBase64 returns base64-encoded image bytes, media type, and dimensions.
func EncodeScreenshotBase64(img image.Image) (b64, mediaType string, w, h int, err error) {
	raw, mt, err := EncodeScreenshot(img)
	if err != nil {
		return "", "", 0, 0, err
	}
	b := img.Bounds()
	return base64.StdEncoding.EncodeToString(raw), mt, b.Dx(), b.Dy(), nil
}

func rgbaAt(img image.Image, x, y int) color.RGBA {
	if r, ok := img.(*image.RGBA); ok {
		return r.RGBAAt(x, y)
	}
	c := color.RGBAModel.Convert(img.At(x, y)).(color.RGBA)
	return c
}

func bilerpByte(c00, c10, c01, c11 uint8, fx, fy float64) uint8 {
	top := float64(c00)*(1-fx) + float64(c10)*fx
	bot := float64(c01)*(1-fx) + float64(c11)*fx
	v := math.Round(top*(1-fy) + bot*fy)
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(v)
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
