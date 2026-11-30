package provider

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strings"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/openai/openai-go/v3"
)

// Classify 把 provider 返回的错误归入闭集。
//
// SDK 的错误对象带 HTTP 状态码，优先用它判定；只有「上下文超长」这类
// 用同一个状态码表达多种含义的情况才看错误文本。
func Classify(err error) errkind.Kind {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errkind.Timeout
	}
	if errors.Is(err, context.Canceled) {
		return errkind.Canceled
	}

	var openaiErr *openai.Error
	if errors.As(err, &openaiErr) {
		return classifyStatus(openaiErr.StatusCode, err)
	}
	var anthropicErr *anthropic.Error
	if errors.As(err, &anthropicErr) {
		return classifyStatus(anthropicErr.StatusCode, err)
	}

	var netErr net.Error
	if errors.As(err, &netErr) {
		return errkind.Network
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return errkind.Network
	}
	return errkind.Internal
}

// classifyStatus 把 HTTP 状态码映射到闭集。
func classifyStatus(code int, err error) errkind.Kind {
	switch {
	case code == 401 || code == 403:
		return errkind.Auth
	case code == 404:
		return errkind.NotFound
	case code == 408 || code == 504:
		return errkind.Timeout
	case code == 429:
		return errkind.RateLimit
	case code == 400:
		if looksLikeContextOverflow(err) {
			return errkind.ContextOverflow
		}
		return errkind.InvalidArgs
	case code >= 500:
		return errkind.Network
	default:
		return errkind.Internal
	}
}

// looksLikeContextOverflow 识别「上下文超长」。各家供应商都用 400 表达它，
// 且没有稳定的错误码，只能看文本；识别不到时按普通的参数错误处理。
func looksLikeContextOverflow(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"context length",
		"context window",
		"maximum context",
		"context_length_exceeded",
		"too many tokens",
		"prompt is too long",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}
