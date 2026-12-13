package media

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/virtualzone/ftp2rtsp/internal/streamer"
)

// JPEGStore keeps the last frame of a camera as a JPEG file.
type JPEGStore struct {
	Path    string // e.g. /data/.state/cam/last.jpg
	Quality int    // default 90
}

// Save writes frame (raw yuv420p) as JPEG, atomically.
func (s *JPEGStore) Save(spec streamer.Spec, frame []byte) error {
	if len(frame) != spec.FrameSize() {
		return fmt.Errorf("frame has %d bytes, want %d", len(frame), spec.FrameSize())
	}
	q := s.Quality
	if q <= 0 {
		q = 90
	}
	ySize := spec.Width * spec.Height
	cSize := ySize / 4
	img := &image.YCbCr{
		Y: frame[:ySize], Cb: frame[ySize : ySize+cSize], Cr: frame[ySize+cSize:],
		YStride: spec.Width, CStride: spec.Width / 2,
		SubsampleRatio: image.YCbCrSubsampleRatio420,
		Rect:           image.Rect(0, 0, spec.Width, spec.Height),
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: q}); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o755); err != nil {
		return err
	}
	tmp := s.Path + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.Path)
}

// Load reads the JPEG and returns raw yuv420p, or (nil, nil) if there is no
// stored frame or its size does not match spec.
func (s *JPEGStore) Load(spec streamer.Spec) ([]byte, error) {
	data, err := os.ReadFile(s.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", s.Path, err)
	}
	b := img.Bounds()
	if b.Dx() != spec.Width || b.Dy() != spec.Height {
		return nil, nil // different resolution configured: ignore
	}
	return toYUV420(img, spec), nil
}

func toYUV420(img image.Image, spec streamer.Spec) []byte {
	w, h := spec.Width, spec.Height
	out := make([]byte, spec.FrameSize())
	ySize := w * h
	cSize := ySize / 4
	if yc, ok := img.(*image.YCbCr); ok && yc.SubsampleRatio == image.YCbCrSubsampleRatio420 {
		for y := 0; y < h; y++ {
			copy(out[y*w:(y+1)*w], yc.Y[y*yc.YStride:y*yc.YStride+w])
		}
		for y := 0; y < h/2; y++ {
			copy(out[ySize+y*(w/2):ySize+(y+1)*(w/2)], yc.Cb[y*yc.CStride:y*yc.CStride+w/2])
			copy(out[ySize+cSize+y*(w/2):ySize+cSize+(y+1)*(w/2)], yc.Cr[y*yc.CStride:y*yc.CStride+w/2])
		}
		return out
	}
	// generic path: exact luma, chroma from the top-left pixel of each 2x2 block
	b := img.Bounds()
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.YCbCrModel.Convert(img.At(b.Min.X+x, b.Min.Y+y)).(color.YCbCr)
			out[y*w+x] = c.Y
			if x%2 == 0 && y%2 == 0 {
				ci := (y/2)*(w/2) + x/2
				out[ySize+ci] = c.Cb
				out[ySize+cSize+ci] = c.Cr
			}
		}
	}
	return out
}
