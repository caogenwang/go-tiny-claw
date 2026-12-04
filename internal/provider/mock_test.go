package provider

import (
	"context"
	"errors"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

func TestMockProviderSequence(t *testing.T) {
	m := &MockProvider{
		Responses: []MockResponse{
			TextResponse("第一轮"),
			TextResponse("第二轮"),
		},
		Default: &MockResponse{Message: &schema.Message{Role: schema.RoleAssistant, Content: "默认"}},
	}
	ctx := context.Background()

	for i, want := range []string{"第一轮", "第二轮", "默认", "默认"} {
		msg, err := m.Generate(ctx, nil, nil)
		if err != nil {
			t.Fatalf("第 %d 轮: %v", i+1, err)
		}
		if msg.Content != want {
			t.Fatalf("第 %d 轮期望 %q，得到 %q", i+1, want, msg.Content)
		}
	}
	if len(m.Calls) != 4 {
		t.Fatalf("Calls 应记录 4 次，实际 %d", len(m.Calls))
	}
}

func TestMockProviderErr(t *testing.T) {
	sentinel := errors.New("网络错误")
	m := &MockProvider{
		Responses: []MockResponse{ErrResponse(sentinel)},
		Default:   &MockResponse{Err: sentinel},
	}
	if _, err := m.Generate(context.Background(), nil, nil); !errors.Is(err, sentinel) {
		t.Fatalf("应返回 sentinel 错误，得到 %v", err)
	}
}

func TestMockProviderExhaustedWithoutDefault(t *testing.T) {
	m := &MockProvider{}
	if _, err := m.Generate(context.Background(), nil, nil); err == nil {
		t.Fatal("耗尽且无默认值时应返回错误")
	}
}
