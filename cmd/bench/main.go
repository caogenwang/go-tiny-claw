package main

import (
	"context"
	"flag"
	"log"

	"github.com/caogenwang/go-tiny-claw/internal/eval"
	"github.com/caogenwang/go-tiny-claw/internal/provider"
)

func main() {
	baseURLPtr := flag.String("base-url", "", "OpenAI 兼容端点；留空则读 CLAW_BASE_URL，再缺省为智谱")
	modelPtr := flag.String("model", "", "模型名；留空则读 CLAW_MODEL，再缺省为 glm-4.5-air")
	flag.Parse()

	ep, err := provider.ResolveEndpoint(*baseURLPtr, *modelPtr, "")
	if err != nil {
		log.Fatalf("解析模型端点失败: %v", err)
	}

	// 内置评测集按轨道分组：harness 轨道测内核机制，model 轨道测任务完成度。
	testcases := eval.DefaultSuite()

	llm := provider.NewOpenAICompatibleProvider(ep.BaseURL, ep.APIKey, ep.Model)
	runner := eval.NewBenchmarkRunner(llm, ep.Model)
	runner.RunSuite(context.Background(), testcases)
}
