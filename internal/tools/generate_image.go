package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	imageprovider "github.com/caogenwang/go-tiny-claw/internal/provider/image"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

const maxImagePrompt = 8192
const MaxImageBytes = 10 << 20

var imageID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

type GenerateImageTool struct {
	provider imageprovider.Provider
	resource func(string) ([]byte, error)
	limit    *Limiter
}
type Limiter struct{ ch chan struct{} }

func NewImageLimiter(n int) *Limiter {
	if n < 1 {
		n = 1
	}
	return &Limiter{make(chan struct{}, n)}
}
func (l *Limiter) acquire(ctx context.Context) error {
	select {
	case l.ch <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (l *Limiter) release() { <-l.ch }
func NewGenerateImageTool(p imageprovider.Provider, resource func(string) ([]byte, error), limiter *Limiter) *GenerateImageTool {
	return &GenerateImageTool{p, resource, limiter}
}
func (t *GenerateImageTool) Name() string   { return "generate_image" }
func (t *GenerateImageTool) Spec() ToolSpec { return ToolSpec{SideEffect: true} }
func (t *GenerateImageTool) Meta() schema.ToolMeta {
	return schema.ToolMeta{SideEffect: schema.SideEffectWrite, Timeout: 120 * time.Second, Idempotent: false}
}
func (t *GenerateImageTool) Definition() schema.ToolDefinition {
	return schema.ToolDefinition{Name: t.Name(), Description: "使用已授权的图片服务生成图片并返回产物引用。服务未配置时明确失败。", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"prompt": map[string]any{"type": "string"}, "reference_resource": map[string]any{"type": "string"}, "aspect_ratio": map[string]any{"type": "string", "enum": []string{"16:9"}}, "resolution": map[string]any{"type": "string", "enum": []string{"2K"}}, "format": map[string]any{"type": "string", "enum": []string{"png"}}}, "required": []string{"prompt", "aspect_ratio", "resolution", "format"}}}
}

type imageArgs struct {
	Prompt            string `json:"prompt"`
	ReferenceResource string `json:"reference_resource"`
	AspectRatio       string `json:"aspect_ratio"`
	Resolution        string `json:"resolution"`
	Format            string `json:"format"`
}

func (t *GenerateImageTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	output, _, err := t.generate(ctx, raw)
	return output, err
}

func (t *GenerateImageTool) generate(ctx context.Context, raw json.RawMessage) (string, *schema.ImageReceipt, error) {
	var a imageArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", nil, errkind.Wrap(errkind.InvalidArgs, err)
	}
	if t.provider == nil {
		return "", nil, errkind.Wrap(errkind.Denied, imageprovider.ErrUnavailable)
	}
	a.Prompt = strings.TrimSpace(a.Prompt)
	if a.Prompt == "" || len(a.Prompt) > maxImagePrompt || a.AspectRatio != "16:9" || a.Resolution != "2K" || a.Format != "png" {
		return "", nil, errkind.Errorf(errkind.InvalidArgs, "图片参数不合法")
	}
	var ref []byte
	var err error
	if a.ReferenceResource != "" {
		if t.resource == nil {
			return "", nil, errkind.Errorf(errkind.Denied, "参考资源未授权")
		}
		ref, err = t.resource(a.ReferenceResource)
		if err != nil {
			return "", nil, errkind.Wrap(errkind.Denied, err)
		}
	}
	if t.limit != nil {
		if err := t.limit.acquire(ctx); err != nil {
			return "", nil, errkind.Wrap(errkind.Canceled, err)
		}
		defer t.limit.release()
	}
	artifact, err := t.provider.Generate(ctx, imageprovider.Request{Prompt: a.Prompt, Reference: ref, AspectRatio: a.AspectRatio, Resolution: a.Resolution, Format: a.Format})
	if err != nil {
		kind := errkind.Internal
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			kind = errkind.Timeout
		case errors.Is(err, context.Canceled):
			kind = errkind.Canceled
		}
		return "", nil, errkind.Wrap(kind, err)
	}
	if artifact.Status != "completed" || artifact.Type != "image" || artifact.Format != "png" || artifact.Bytes <= 0 || artifact.Bytes > MaxImageBytes || !imageID.MatchString(artifact.ID) || artifact.Width <= 0 || artifact.Height <= 0 {
		return "", nil, errkind.Errorf(errkind.Internal, "图片产物未通过完整性校验")
	}
	receipt := &schema.ImageReceipt{ID: artifact.ID, Width: artifact.Width, Height: artifact.Height, Bytes: artifact.Bytes}
	return fmt.Sprintf(`{"artifact_id":%q,"type":"image","format":"png","width":%d,"height":%d,"status":"completed"}`, artifact.ID, artifact.Width, artifact.Height), receipt, nil
}
