// Package images turns an image a person gave into a small square one. The
// image is attacker-controlled input, so it is judged by its bytes (never by
// what a request called it), its size is read from the header before anything
// is decoded, only the first frame of a GIF is read, the number of decodes at
// once is bounded, and what is kept is a new 256 x 256 PNG made from the
// pixels: nothing of the original, metadata included, survives. SVG is never
// accepted.
//
// The package imports the standard library and golang.org/x/image only, and
// knows nothing of HTTP or storage: Normalize is its whole interface.
package images

import (
	"bytes"
	"errors"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"sync"

	"golang.org/x/image/draw"
	"golang.org/x/image/webp"
)

const (
	// MaxPixels is the most pixels the header of an image may declare.
	MaxPixels = 40_000_000
	// Size is the width and height of the image Normalize makes.
	Size = 256
)

// ErrType: the bytes are not a PNG, JPEG, WebP or GIF image (SVG included).
var ErrType = errors.New("images: not a PNG, JPEG, WebP or GIF image")

// ErrInvalid: the bytes look like an image of an accepted type but do not decode.
var ErrInvalid = errors.New("images: the image does not decode")

// ErrTooLarge is the refusal of an image that is too big: more than Limit
// bytes (Pixels false), or a header that declares more than Limit pixels
// (Pixels true). Nothing is decoded in either case.
type ErrTooLarge struct {
	Limit  int64
	Pixels bool
}

func (e ErrTooLarge) Error() string {
	if e.Pixels {
		return "images: the image has too many pixels"
	}
	return "images: the image is too large"
}

// Image is a normalized image: Data is a PNG of Width x Height pixels.
type Image struct {
	Data          []byte
	Type          string // the media type of Data: "image/png"
	Width, Height int
}

// Sniff names the format of the bytes by their signature: "png", "jpeg",
// "gif" or "webp", "" for anything else.
func Sniff(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return "png"
	case bytes.HasPrefix(b, []byte("\xff\xd8\xff")):
		return "jpeg"
	case bytes.HasPrefix(b, []byte("GIF87a")), bytes.HasPrefix(b, []byte("GIF89a")):
		return "gif"
	case len(b) >= 12 && bytes.Equal(b[:4], []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WEBP")):
		return "webp"
	}
	return ""
}

// decodeBudget is the pixels that may be being decoded at once: two images of
// the most the header allows (a decoder allocates the size the header declares,
// a truncated file notwithstanding).
const decodeBudget = 2 * MaxPixels

var gate = &weighed{cap: decodeBudget, wake: make(chan struct{})}

// weighed is a counting semaphore of pixels.
type weighed struct {
	mu   sync.Mutex
	used int64
	cap  int64
	wake chan struct{}
}

func (g *weighed) acquire(n int64) {
	for {
		g.mu.Lock()
		if g.used+n <= g.cap {
			g.used += n
			g.mu.Unlock()
			return
		}
		wait := g.wake
		g.mu.Unlock()
		<-wait
	}
}

func (g *weighed) release(n int64) {
	g.mu.Lock()
	g.used -= n
	close(g.wake)
	g.wake = make(chan struct{})
	g.mu.Unlock()
}

// Normalize reads an image from r (at most limit bytes: ErrTooLarge past that,
// without reading further), checks its type by its bytes (ErrType), reads its
// size from the header (ErrTooLarge over MaxPixels, before any pixel is
// allocated), decodes it (ErrInvalid; the first frame of a GIF), crops the
// centre to a square, scales it to Size x Size and encodes it as a PNG, with
// an alpha channel only when something in it is transparent. A JPEG's EXIF
// orientation is applied; all other metadata is dropped by construction.
// It waits for its turn when decodes of large images are already under way.
func Normalize(r io.Reader, limit int64) (Image, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return Image{}, err
	}
	if int64(len(data)) > limit {
		return Image{}, ErrTooLarge{Limit: limit}
	}
	kind := Sniff(data)
	if kind == "" {
		return Image{}, ErrType
	}
	// The size is read from the header: nothing is allocated for pixels yet.
	var cfg image.Config
	switch kind {
	case "png":
		cfg, err = png.DecodeConfig(bytes.NewReader(data))
	case "jpeg":
		cfg, err = jpeg.DecodeConfig(bytes.NewReader(data))
	case "gif":
		cfg, err = gif.DecodeConfig(bytes.NewReader(data))
	case "webp":
		cfg, err = webp.DecodeConfig(bytes.NewReader(data))
	}
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return Image{}, ErrInvalid
	}
	px := int64(cfg.Width) * int64(cfg.Height)
	if px > MaxPixels {
		return Image{}, ErrTooLarge{Limit: MaxPixels, Pixels: true}
	}
	gate.acquire(px)
	defer gate.release(px)

	var src image.Image
	switch kind {
	case "png":
		src, err = png.Decode(bytes.NewReader(data))
	case "jpeg":
		src, err = jpeg.Decode(bytes.NewReader(data))
	case "gif":
		// Decode reads the first frame only; the others are never allocated.
		src, err = gif.Decode(bytes.NewReader(data))
	case "webp":
		src, err = webp.Decode(bytes.NewReader(data))
	}
	if err != nil || src == nil {
		return Image{}, ErrInvalid
	}
	if b := src.Bounds(); int64(b.Dx())*int64(b.Dy()) > MaxPixels {
		return Image{}, ErrTooLarge{Limit: MaxPixels, Pixels: true}
	}
	sq := square(src)
	if kind == "jpeg" {
		sq = orient(sq, exifOrientation(data))
	}
	out, err := encode(sq)
	if err != nil {
		return Image{}, err
	}
	return Image{Data: out, Type: "image/png", Width: Size, Height: Size}, nil
}

// square is the centre square of src, scaled to Size x Size.
func square(src image.Image) *image.NRGBA {
	b := src.Bounds()
	side := min(b.Dx(), b.Dy())
	x0 := b.Min.X + (b.Dx()-side)/2
	y0 := b.Min.Y + (b.Dy()-side)/2
	crop := image.Rect(x0, y0, x0+side, y0+side)
	dst := image.NewNRGBA(image.Rect(0, 0, Size, Size))
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, crop, draw.Src, nil)
	return dst
}

// orient turns the picture as the camera's orientation (EXIF 1 to 8) says:
// the orientation is the one piece of metadata that changes how the picture
// looks, and the rest is dropped. Of the square it is an exact move of pixels.
func orient(m *image.NRGBA, o int) *image.NRGBA {
	if o < 2 || o > 8 {
		return m
	}
	n := Size
	out := image.NewNRGBA(m.Bounds())
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			var dx, dy int
			switch o {
			case 2:
				dx, dy = n-1-x, y
			case 3:
				dx, dy = n-1-x, n-1-y
			case 4:
				dx, dy = x, n-1-y
			case 5:
				dx, dy = y, x
			case 6:
				dx, dy = n-1-y, x
			case 7:
				dx, dy = n-1-y, n-1-x
			case 8:
				dx, dy = y, n-1-x
			}
			out.SetNRGBA(dx, dy, m.NRGBAAt(x, y))
		}
	}
	return out
}

// exifOrientation reads the orientation tag of a JPEG's EXIF block, 0 when
// there is none. It reads a few bytes of the header and nothing else.
func exifOrientation(b []byte) int {
	i := 2
	for i+4 <= len(b) {
		if b[i] != 0xff {
			return 0
		}
		m := b[i+1]
		if m == 0xff { // padding
			i++
			continue
		}
		if m == 0xd8 || (m >= 0xd0 && m <= 0xd7) || m == 0x01 { // no length
			i += 2
			continue
		}
		if m == 0xda || m == 0xd9 { // the scan: the headers are over
			return 0
		}
		n := int(b[i+2])<<8 | int(b[i+3])
		if n < 2 || i+2+n > len(b) {
			return 0
		}
		if m == 0xe1 {
			if o := tiffOrientation(b[i+4 : i+2+n]); o != 0 {
				return o
			}
		}
		i += 2 + n
	}
	return 0
}

func tiffOrientation(seg []byte) int {
	if !bytes.HasPrefix(seg, []byte("Exif\x00\x00")) {
		return 0
	}
	t := seg[6:]
	if len(t) < 8 {
		return 0
	}
	var u16 func([]byte) int
	var u32 func([]byte) int
	switch string(t[:2]) {
	case "II":
		u16 = func(p []byte) int { return int(p[0]) | int(p[1])<<8 }
		u32 = func(p []byte) int { return int(p[0]) | int(p[1])<<8 | int(p[2])<<16 | int(p[3])<<24 }
	case "MM":
		u16 = func(p []byte) int { return int(p[0])<<8 | int(p[1]) }
		u32 = func(p []byte) int { return int(p[0])<<24 | int(p[1])<<16 | int(p[2])<<8 | int(p[3]) }
	default:
		return 0
	}
	off := u32(t[4:8])
	if off < 8 || off+2 > len(t) {
		return 0
	}
	n := u16(t[off:])
	for k := 0; k < n; k++ {
		e := off + 2 + 12*k
		if e+12 > len(t) {
			return 0
		}
		if u16(t[e:]) == 0x0112 {
			if v := u16(t[e+8:]); v >= 1 && v <= 8 {
				return v
			}
			return 0
		}
	}
	return 0
}

// encode writes the square as a PNG: a new file made from the pixels alone, so
// there is no metadata in it, whatever the original carried. An image without
// transparency is written without an alpha channel.
func encode(m *image.NRGBA) ([]byte, error) {
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestCompression}
	var img image.Image = m
	if m.Opaque() {
		rgba := image.NewRGBA(m.Bounds())
		for i := 0; i < len(m.Pix); i += 4 {
			rgba.Pix[i], rgba.Pix[i+1], rgba.Pix[i+2], rgba.Pix[i+3] = m.Pix[i], m.Pix[i+1], m.Pix[i+2], 0xff
		}
		img = rgba
	}
	if err := enc.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
