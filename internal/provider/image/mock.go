package image

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	"image/png"
)

type MockProvider struct {
	Image []byte
	Err   error
	Calls int
}

func (m *MockProvider) Generate(ctx context.Context, r Request) (Artifact, error) {
	if err := ctx.Err(); err != nil {
		return Artifact{}, err
	}
	m.Calls++
	if m.Err != nil {
		return Artifact{}, m.Err
	}
	data := m.Image
	if len(data) == 0 {
		var b bytes.Buffer
		png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2048, 1152)))
		data = b.Bytes()
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return Artifact{}, fmt.Errorf("mock image invalid: %w", err)
	}
	sum := sha256.Sum256(data)
	return Artifact{ID: fmt.Sprintf("image_%x", sum[:6]), Type: "image", Format: "png", Width: img.Bounds().Dx(), Height: img.Bounds().Dy(), Bytes: len(data), Status: "completed"}, nil
}

var _ Provider = (*MockProvider)(nil)
var ErrUnavailable = errors.New("图片生成服务不可用")
