package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	imageprovider "github.com/caogenwang/go-tiny-claw/internal/provider/image"
	"image"
	"image/png"
	"strings"
	"testing"
)

func validPNG(t *testing.T) []byte {
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2048, 1152))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}
func TestGenerateImageTool(t *testing.T) {
	mock := &imageprovider.MockProvider{Image: validPNG(t)}
	tool := NewGenerateImageTool(mock, func(id string) ([]byte, error) {
		if id != "reference-style" {
			return nil, errors.New("bad")
		}
		return []byte("style"), nil
	}, NewImageLimiter(1))
	raw, _ := json.Marshal(map[string]string{"prompt": "画架构图", "reference_resource": "reference-style", "aspect_ratio": "16:9", "resolution": "2K", "format": "png"})
	out, err := tool.Execute(context.Background(), raw)
	if err != nil || !strings.Contains(out, "image_") || mock.Calls != 1 {
		t.Fatal(out, err, mock.Calls)
	}
	if _, err := tool.Execute(context.Background(), []byte(`{"prompt":"x","aspect_ratio":"1:1","resolution":"2K","format":"png"}`)); err == nil {
		t.Fatal("accepted invalid ratio")
	}
	unavailable := NewGenerateImageTool(nil, nil, nil)
	if _, err := unavailable.Execute(context.Background(), raw); !errors.Is(err, imageprovider.ErrUnavailable) {
		t.Fatal(err)
	}
}
func TestGenerateImageCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tool := NewGenerateImageTool(&imageprovider.MockProvider{}, nil, NewImageLimiter(1))
	_, err := tool.Execute(ctx, []byte(`{"prompt":"x","aspect_ratio":"16:9","resolution":"2K","format":"png"}`))
	if err == nil {
		t.Fatal("not canceled")
	}
}
