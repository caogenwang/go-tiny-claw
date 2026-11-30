package provider

import (
	"fmt"
	"os"
)

// DefaultZhipuBaseURL 是智谱的 OpenAI 兼容端点。
const DefaultZhipuBaseURL = "https://open.bigmodel.cn/api/paas/v4/"

// DefaultModel 是未指定模型时的默认值。
const DefaultModel = "glm-4.5-air"

// Endpoint 是一次运行要用的模型端点配置。
type Endpoint struct {
	BaseURL string
	APIKey  string
	Model   string
}

// ResolveEndpoint 按「显式参数 → 环境变量 → 默认值」的顺序解析本次运行的端点。
// 远程端点缺少凭证时返回错误，避免带着空 key 发出请求；
// 本地端点（如 LM Studio）不要求凭证。
func ResolveEndpoint(baseURL, model, apiKey string) (Endpoint, error) {
	ep := Endpoint{
		BaseURL: firstNonEmpty(baseURL, os.Getenv("CLAW_BASE_URL"), DefaultZhipuBaseURL),
		Model:   firstNonEmpty(model, os.Getenv("CLAW_MODEL"), DefaultModel),
		APIKey:  firstNonEmpty(apiKey, os.Getenv("CLAW_API_KEY"), os.Getenv("ZHIPU_API_KEY")),
	}
	if ep.APIKey == "" && ep.BaseURL == DefaultZhipuBaseURL {
		return ep, fmt.Errorf("远程端点 %s 需要 CLAW_API_KEY 或 ZHIPU_API_KEY；本地端点请用 -base-url 指定", ep.BaseURL)
	}
	return ep, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
