package app

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"

	"golang.org/x/image/bmp"
	"golang.org/x/image/tiff"
)

func TestImagePreparationFormatsBoundsAndPrivateURLs(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 400, 200))
	for x := 0; x < 400; x++ {
		for y := 0; y < 200; y++ {
			img.Set(x, y, color.RGBA{R: 200, G: 90, B: 30, A: 255})
		}
	}
	for _, test := range []struct {
		name   string
		encode func(*bytes.Buffer) error
		mime   string
	}{
		{"JPEG", func(b *bytes.Buffer) error { return jpeg.Encode(b, img, nil) }, "image/jpeg"},
		{"PNG", func(b *bytes.Buffer) error { return png.Encode(b, img) }, "image/png"},
		{"GIF", func(b *bytes.Buffer) error { return gif.Encode(b, img, nil) }, "image/gif"},
		{"BMP", func(b *bytes.Buffer) error { return bmp.Encode(b, img) }, "image/jpeg"},
		{"TIFF", func(b *bytes.Buffer) error { return tiff.Encode(b, img, nil) }, "image/jpeg"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var encoded bytes.Buffer
			if err := test.encode(&encoded); err != nil {
				t.Fatal(err)
			}
			payload, err := prepareImage(encoded.Bytes(), 2<<20, 100, 100, nil)
			if err != nil {
				t.Fatal(err)
			}
			if payload.MIMEType != test.mime || strings.Contains(payload.DataURL, "http") || !strings.HasPrefix(payload.DataURL, "data:"+test.mime+";base64,") {
				t.Fatal("invalid provider image", payload)
			}
			data, err := base64.StdEncoding.DecodeString(strings.SplitN(payload.DataURL, ",", 2)[1])
			if err != nil {
				t.Fatal(err)
			}
			config, _, err := image.DecodeConfig(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			if config.Width != 100 || config.Height != 50 || payload.SizeBytes != len(data) {
				t.Fatal("incorrect resize/size", config, payload.SizeBytes)
			}
		})
	}
}
func TestImagePreparationEXIFOrientation(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 80, 40))
	var original bytes.Buffer
	if err := jpeg.Encode(&original, img, nil); err != nil {
		t.Fatal(err)
	}
	// JPEG APP1 contains a little-endian TIFF IFD with Orientation=6 (90° clockwise).
	exif := []byte{'E', 'x', 'i', 'f', 0, 0, 'I', 'I', 42, 0, 8, 0, 0, 0, 1, 0, 0x12, 1, 3, 0, 1, 0, 0, 0, 6, 0, 0, 0, 0, 0, 0, 0}
	data := []byte{0xff, 0xd8, 0xff, 0xe1, 0, byte(len(exif) + 2)}
	data = append(data, exif...)
	data = append(data, original.Bytes()[2:]...)
	payload, err := prepareImage(data, 2<<20, 100, 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	output, err := base64.StdEncoding.DecodeString(strings.SplitN(payload.DataURL, ",", 2)[1])
	if err != nil {
		t.Fatal(err)
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(output))
	if err != nil {
		t.Fatal(err)
	}
	if config.Width != 40 || config.Height != 80 {
		t.Fatal("EXIF orientation was ignored", config)
	}
}
func TestImagePreparationAnnotationAndValidation(t *testing.T) {
	data := workerJPEG(t)
	face := FaceAnnotation{PersonID: "p", PersonName: "Kelly", Label: 1, ImageWidth: 100, ImageHeight: 100, X1: 10, Y1: 20, X2: 60, Y2: 70}
	payload, err := prepareImage(data, 2<<20, 40, 40, []FaceAnnotation{face})
	if err != nil {
		t.Fatal(err)
	}
	if payload.Detail != "high" || payload.AnnotatedFaces != 1 || payload.MIMEType != "image/jpeg" {
		t.Fatal("annotation metadata missing", payload)
	}
	invalid := face
	invalid.ImageWidth = 0
	if _, err := prepareImage(data, 2<<20, 100, 100, []FaceAnnotation{invalid}); err == nil {
		t.Fatal("invalid coordinates accepted")
	}
	for _, input := range [][]byte{nil, []byte("not image"), data} {
		maxBytes := 2 << 20
		if bytes.Equal(input, data) {
			maxBytes = 10
		}
		if _, err := prepareImage(input, maxBytes, 100, 100, nil); err == nil {
			t.Fatal("invalid/oversized image accepted")
		}
	}
}
