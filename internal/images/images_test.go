package images

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"testing"
)

var (
	red  = color.NRGBA{255, 0, 0, 255}
	blue = color.NRGBA{0, 0, 255, 255}
)

func fill(w, h int, left, right color.NRGBA) *image.NRGBA {
	m := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if x < w/2 {
				m.SetNRGBA(x, y, left)
			} else {
				m.SetNRGBA(x, y, right)
			}
		}
	}
	return m
}

func pngOf(t *testing.T, m image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func normalize(t *testing.T, data []byte) Image {
	t.Helper()
	img, err := Normalize(bytes.NewReader(data), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func decode(t *testing.T, img Image) image.Image {
	t.Helper()
	m, err := png.Decode(bytes.NewReader(img.Data))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func near(a color.Color, b color.NRGBA) bool {
	r, g, bl, _ := a.RGBA()
	d := func(x uint32, y uint8) bool {
		v := int(x >> 8)
		return v-int(y) < 24 && int(y)-v < 24
	}
	return d(r, b.R) && d(g, b.G) && d(bl, b.B)
}

func TestSniffByBytes(t *testing.T) {
	t.Parallel()
	p := pngOf(t, fill(4, 4, red, blue))
	if Sniff(p) != "png" {
		t.Fatal("png")
	}
	var j bytes.Buffer
	jpeg.Encode(&j, fill(8, 8, red, blue), nil)
	if Sniff(j.Bytes()) != "jpeg" || Sniff([]byte("GIF89a....")) != "gif" || Sniff([]byte("RIFF\x00\x00\x00\x00WEBPVP8 ")) != "webp" {
		t.Fatal("sniff")
	}
	for _, bad := range []string{"", "<svg xmlns='http://www.w3.org/2000/svg'/>", "<?xml version='1.0'?><svg/>", "hello", "%PDF-1.4"} {
		if _, err := Normalize(bytes.NewReader([]byte(bad)), 1<<20); !errors.Is(err, ErrType) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
}

func TestSizeLimitInBytes(t *testing.T) {
	t.Parallel()
	p := pngOf(t, fill(64, 64, red, blue))
	if _, err := Normalize(bytes.NewReader(p), int64(len(p))); err != nil {
		t.Fatalf("exactly the limit: %v", err)
	}
	_, err := Normalize(bytes.NewReader(p), int64(len(p))-1)
	var tl ErrTooLarge
	if !errors.As(err, &tl) || tl.Pixels || tl.Limit != int64(len(p))-1 {
		t.Fatalf("%v", err)
	}
}

// withSize changes the size an IHDR declares (and its checksum): a small file that
// claims a picture of billions of pixels.
func withSize(t *testing.T, p []byte, w, h uint32) []byte {
	t.Helper()
	out := append([]byte(nil), p...)
	// signature 8, length 4, "IHDR" 4, then width and height.
	binary.BigEndian.PutUint32(out[16:], w)
	binary.BigEndian.PutUint32(out[20:], h)
	binary.BigEndian.PutUint32(out[29:], crc32.ChecksumIEEE(out[12:29]))
	return out
}

func TestPixelLimitIsReadFromTheHeader(t *testing.T) {
	t.Parallel()
	for _, dim := range [][2]uint32{{30000, 30000}, {10000, 6000}} { // 900 and 60 million pixels, in 70 bytes
		bomb := withSize(t, pngOf(t, fill(2, 2, red, blue)), dim[0], dim[1])
		_, err := Normalize(bytes.NewReader(bomb), 1<<20)
		var tl ErrTooLarge
		if !errors.As(err, &tl) || !tl.Pixels || tl.Limit != MaxPixels {
			t.Fatalf("%v: %v", dim, err)
		}
	}
	var tl ErrTooLarge
	// Right at the limit the header is accepted (the data is short, so it does not decode).
	edge := withSize(t, pngOf(t, fill(2, 2, red, blue)), 8000, 5000)
	if _, err := Normalize(bytes.NewReader(edge), 1<<20); !errors.Is(err, ErrInvalid) {
		t.Fatalf("40 million pixels: %v", err)
	}
	over := withSize(t, pngOf(t, fill(2, 2, red, blue)), 8001, 5000)
	if _, err := Normalize(bytes.NewReader(over), 1<<20); !errors.As(err, &tl) {
		t.Fatalf("40,005,000 pixels: %v", err)
	}
}

func TestInvalidImages(t *testing.T) {
	t.Parallel()
	p := pngOf(t, fill(64, 64, red, blue))
	for name, data := range map[string][]byte{
		"signature only": []byte("\x89PNG\r\n\x1a\n"),
		"truncated png":  p[:len(p)/2],
		"jpeg signature": []byte("\xff\xd8\xff\xe0garbage"),
		"gif signature":  []byte("GIF89a"),
		"riff":           []byte("RIFF\x04\x00\x00\x00WEBPxxxx"),
	} {
		if _, err := Normalize(bytes.NewReader(data), 1<<20); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestOnlyTheFirstFrameOfAGIF(t *testing.T) {
	t.Parallel()
	pal := color.Palette{color.NRGBA{255, 0, 0, 255}, color.NRGBA{0, 0, 255, 255}}
	f1, f2 := image.NewPaletted(image.Rect(0, 0, 32, 32), pal), image.NewPaletted(image.Rect(0, 0, 32, 32), pal)
	for i := range f2.Pix {
		f2.Pix[i] = 1
	}
	var b bytes.Buffer
	if err := gif.EncodeAll(&b, &gif.GIF{Image: []*image.Paletted{f1, f2}, Delay: []int{1, 1}}); err != nil {
		t.Fatal(err)
	}
	m := decode(t, normalize(t, b.Bytes()))
	if !near(m.At(128, 128), red) {
		t.Fatalf("the picture is %v, not the first frame", m.At(128, 128))
	}
}

func TestCropAndScale(t *testing.T) {
	t.Parallel()
	// 400 x 200: the centre square is x 100 to 300, red then blue.
	img := normalize(t, pngOf(t, fill(400, 200, red, blue)))
	if img.Width != 256 || img.Height != 256 || img.Type != "image/png" {
		t.Fatalf("%+v", img)
	}
	m := decode(t, img)
	if b := m.Bounds(); b.Dx() != 256 || b.Dy() != 256 {
		t.Fatal(b)
	}
	if !near(m.At(10, 128), red) || !near(m.At(245, 128), blue) {
		t.Fatalf("%v %v", m.At(10, 128), m.At(245, 128))
	}
	// A small one is brought up to the size.
	if m := decode(t, normalize(t, pngOf(t, fill(20, 30, red, blue)))); m.Bounds().Dx() != 256 {
		t.Fatal(m.Bounds())
	}
}

func chunk(kind string, data []byte) []byte {
	var b bytes.Buffer
	binary.Write(&b, binary.BigEndian, uint32(len(data)))
	b.WriteString(kind)
	b.Write(data)
	binary.Write(&b, binary.BigEndian, crc32.ChecksumIEEE(append([]byte(kind), data...)))
	return b.Bytes()
}

func TestMetadataIsDropped(t *testing.T) {
	t.Parallel()
	p := pngOf(t, fill(64, 64, red, blue))
	// A text chunk and a profile right after the header.
	with := append([]byte(nil), p[:33]...)
	with = append(with, chunk("tEXt", []byte("Comment\x00SECRETMETA"))...)
	with = append(with, chunk("eXIf", []byte("SECRETEXIF"))...)
	with = append(with, p[33:]...)
	if !bytes.Contains(with, []byte("SECRETMETA")) {
		t.Fatal("the input has no metadata")
	}
	out := normalize(t, with)
	if bytes.Contains(out.Data, []byte("SECRET")) || bytes.Contains(out.Data, []byte("tEXt")) || bytes.Contains(out.Data, []byte("eXIf")) {
		t.Fatal("metadata survived")
	}
	// A JPEG's comment and EXIF segments.
	var j bytes.Buffer
	jpeg.Encode(&j, fill(64, 64, red, blue), nil)
	jb := j.Bytes()
	seg := func(marker byte, payload string) []byte {
		n := len(payload) + 2
		return append([]byte{0xff, marker, byte(n >> 8), byte(n)}, payload...)
	}
	wj := append([]byte{0xff, 0xd8}, seg(0xfe, "SECRETCOM")...)
	wj = append(wj, seg(0xe1, "Exif\x00\x00SECRETEXIF")...)
	wj = append(wj, jb[2:]...)
	out = normalize(t, wj)
	if bytes.Contains(out.Data, []byte("SECRET")) {
		t.Fatal("jpeg metadata survived")
	}
}

func TestAlphaIsKeptOnlyWhenThereIsSome(t *testing.T) {
	t.Parallel()
	m := fill(64, 64, red, blue)
	opaque := normalize(t, pngOf(t, m))
	cfg, _ := png.DecodeConfig(bytes.NewReader(opaque.Data))
	if cfg.ColorModel != color.RGBAModel {
		t.Fatalf("an opaque picture has %v", cfg.ColorModel)
	}
	m.SetNRGBA(32, 32, color.NRGBA{0, 0, 0, 0})
	for x := 0; x < 64; x++ {
		for y := 0; y < 64; y++ {
			if x < 20 {
				m.SetNRGBA(x, y, color.NRGBA{0, 0, 0, 0})
			}
		}
	}
	cut := normalize(t, pngOf(t, m))
	cfg, _ = png.DecodeConfig(bytes.NewReader(cut.Data))
	if cfg.ColorModel != color.NRGBAModel {
		t.Fatalf("a picture with transparency has %v", cfg.ColorModel)
	}
	if _, _, _, a := decode(t, cut).At(2, 128).RGBA(); a != 0 {
		t.Fatal("the transparent part is not")
	}
}

func TestEXIFOrientationIsApplied(t *testing.T) {
	t.Parallel()
	// Red at the top left, blue elsewhere.
	m := image.NewNRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			if x < 32 && y < 32 {
				m.SetNRGBA(x, y, red)
			} else {
				m.SetNRGBA(x, y, blue)
			}
		}
	}
	var j bytes.Buffer
	jpeg.Encode(&j, m, &jpeg.Options{Quality: 95})
	tiff := []byte("MM\x00\x2a\x00\x00\x00\x08\x00\x01\x01\x12\x00\x03\x00\x00\x00\x01\x00\x06\x00\x00\x00\x00\x00\x00")
	payload := append([]byte("Exif\x00\x00"), tiff...)
	n := len(payload) + 2
	data := append([]byte{0xff, 0xd8, 0xff, 0xe1, byte(n >> 8), byte(n)}, payload...)
	data = append(data, j.Bytes()[2:]...)
	got := decode(t, normalize(t, data))
	// Orientation 6 turns it a quarter clockwise: the top left goes to the top right.
	if !near(got.At(240, 15), red) || !near(got.At(15, 15), blue) {
		t.Fatalf("%v %v", got.At(240, 15), got.At(15, 15))
	}
	plain := decode(t, normalize(t, j.Bytes()))
	if !near(plain.At(15, 15), red) {
		t.Fatal("no orientation changed the picture")
	}
}
