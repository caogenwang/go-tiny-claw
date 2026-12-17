package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	imageprovider "github.com/caogenwang/go-tiny-claw/internal/provider/image"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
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

type waitingImageProvider struct{ started chan struct{} }

func (p waitingImageProvider) Generate(ctx context.Context, _ imageprovider.Request) (imageprovider.Artifact, error) {
	close(p.started)
	<-ctx.Done()
	return imageprovider.Artifact{}, ctx.Err()
}

func TestGenerateImageRegistryEnforcesDeclaredTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider := waitingImageProvider{started: make(chan struct{})}
		tool := NewGenerateImageTool(provider, nil, nil)
		if tool.Meta().Timeout != 120*time.Second {
			t.Fatalf("image timeout changed: %s", tool.Meta().Timeout)
		}
		registry := NewRegistry(t.TempDir())
		registry.Register(tool)
		args := json.RawMessage(`{"prompt":"mock","aspect_ratio":"16:9","resolution":"2K","format":"png"}`)
		done := make(chan schema.ToolResult, 1)
		go func() {
			done <- registry.Execute(context.Background(), schema.ToolCall{ID: "image", Name: tool.Name(), Arguments: args})
		}()
		synctest.Wait()
		select {
		case <-provider.started:
		default:
			t.Fatal("provider was not invoked")
		}
		if len(done) != 0 {
			t.Fatal("provider finished before its declared timeout")
		}
		synctest.Wait() // the virtual clock advances to the 120-second deadline
		result := <-done
		if !result.IsError || result.ErrorKind != errkind.Timeout || !strings.Contains(result.Output, "deadline exceeded") {
			t.Fatalf("timeout was not classified: %+v", result)
		}
	})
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
