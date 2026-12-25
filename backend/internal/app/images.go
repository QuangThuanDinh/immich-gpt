package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"strconv"

	"github.com/disintegration/imaging"
	_ "golang.org/x/image/bmp"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
)

type FaceAnnotation struct {
	PersonID    string  `json:"person_id"`
	PersonName  string  `json:"person_name"`
	Label       int     `json:"label"`
	ImageWidth  float64 `json:"image_width"`
	ImageHeight float64 `json:"image_height"`
	X1          float64 `json:"bounding_box_x1"`
	Y1          float64 `json:"bounding_box_y1"`
	X2          float64 `json:"bounding_box_x2"`
	Y2          float64 `json:"bounding_box_y2"`
}
type ImagePayload struct {
	DataURL        string `json:"data_url"`
	MIMEType       string `json:"mime_type"`
	SizeBytes      int    `json:"size_bytes"`
	Detail         string `json:"detail,omitempty"`
	AnnotatedFaces int    `json:"annotated_faces,omitempty"`
}

func prepareImage(data []byte, maxBytes, width, height int, annotations []FaceAnnotation) (*ImagePayload, error) {
	if len(data) == 0 {
		return nil, errors.New("empty image")
	}
	if maxBytes <= 0 || len(data) > maxBytes {
		return nil, fmt.Errorf("image exceeds maximum size of %d bytes", maxBytes)
	}
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("unsupported or corrupt image: %w", err)
	}
	// Bound decoded memory as well as transfer size (compressed image bombs).
	if config.Width <= 0 || config.Height <= 0 || int64(config.Width)*int64(config.Height) > 80_000_000 {
		return nil, errors.New("image dimensions exceed safe decoding limit")
	}
	img, err := imaging.Decode(bytes.NewReader(data), imaging.AutoOrientation(true))
	if err != nil {
		return nil, fmt.Errorf("image decoding failed: %w", err)
	}
	if len(annotations) > 0 {
		width = 1920
		height = 1920
	}
	if width <= 0 || height <= 0 {
		width = 512
		height = 512
	}
	resized := imaging.Fit(img, width, height, imaging.Lanczos)
	canvas := image.NewRGBA(resized.Bounds())
	draw.Draw(canvas, canvas.Bounds(), &image.Uniform{C: color.White}, image.Point{}, draw.Src)
	draw.Draw(canvas, canvas.Bounds(), resized, resized.Bounds().Min, draw.Over)
	for i, face := range annotations {
		if face.ImageWidth <= 0 || face.ImageHeight <= 0 || face.X2 <= face.X1 || face.Y2 <= face.Y1 {
			return nil, errors.New("invalid recognized face coordinates")
		}
		sx := float64(canvas.Bounds().Dx()) / face.ImageWidth
		sy := float64(canvas.Bounds().Dy()) / face.ImageHeight
		box := image.Rect(int(face.X1*sx), int(face.Y1*sy), int(face.X2*sx), int(face.Y2*sy)).Intersect(canvas.Bounds())
		if box.Empty() {
			return nil, errors.New("recognized face is outside image bounds")
		}
		palette := []color.RGBA{{0, 255, 255, 255}, {255, 215, 0, 255}, {255, 79, 216, 255}, {124, 252, 0, 255}, {255, 140, 0, 255}}
		paint := &image.Uniform{C: palette[i%len(palette)]}
		line := max(3, canvas.Bounds().Dx()/190)
		for _, rect := range []image.Rectangle{image.Rect(box.Min.X, box.Min.Y, box.Max.X, box.Min.Y+line), image.Rect(box.Min.X, box.Max.Y-line, box.Max.X, box.Max.Y), image.Rect(box.Min.X, box.Min.Y, box.Min.X+line, box.Max.Y), image.Rect(box.Max.X-line, box.Min.Y, box.Max.X, box.Max.Y)} {
			draw.Draw(canvas, rect, paint, image.Point{}, draw.Src)
		}
		label := face.Label
		if label <= 0 {
			label = i + 1
		}
		marker := max(40, canvas.Bounds().Dx()/21)
		text := strconv.Itoa(label)
		textImage := image.NewRGBA(image.Rect(0, 0, 8*len(text)+4, 18))
		draw.Draw(textImage, textImage.Bounds(), paint, image.Point{}, draw.Src)
		d := font.Drawer{Dst: textImage, Src: image.Black, Face: basicfont.Face7x13, Dot: fixed.P(2, 14)}
		d.DrawString(text)
		scaled := imaging.Resize(textImage, marker, marker, imaging.NearestNeighbor)
		top := max(0, box.Min.Y-marker)
		draw.Draw(canvas, image.Rect(box.Min.X, top, box.Min.X+marker, top+marker), scaled, image.Point{}, draw.Src)
	}
	var output bytes.Buffer
	mime := "image/jpeg"
	switch {
	case len(annotations) == 0 && (format == "png" || format == "webp"):
		// WebP decoding is pure Go; lossless PNG avoids an unapproved lossy re-encode.
		mime = "image/png"
		err = png.Encode(&output, resized)
	case len(annotations) == 0 && format == "gif":
		mime = "image/gif"
		err = gif.Encode(&output, resized, nil)
	default:
		err = jpeg.Encode(&output, canvas, &jpeg.Options{Quality: 85})
	}
	if err != nil {
		return nil, err
	}
	if output.Len() > maxBytes {
		return nil, errors.New("prepared image exceeds maximum size")
	}
	payload := &ImagePayload{DataURL: "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(output.Bytes()), MIMEType: mime, SizeBytes: output.Len()}
	if len(annotations) > 0 {
		payload.Detail = "high"
		payload.AnnotatedFaces = len(annotations)
	}
	return payload, nil
}

func (s *Server) PrepareImage(ctx context.Context, userID, assetID, size string, annotations []FaceAnnotation) (*ImagePayload, error) {
	client, err := s.NewImmichClient(userID)
	if err != nil {
		return nil, err
	}
	if len(annotations) > 0 {
		size = "preview"
	}
	data, err := client.Thumbnail(ctx, assetID, size)
	if err != nil {
		return nil, fmt.Errorf("fetch thumbnail: %w", err)
	}
	return prepareImage(data, s.Config.MaxImageBytes, s.Config.ThumbnailWidth, s.Config.ThumbnailHeight, annotations)
}
