package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"flag"
	"log"
	"os"

	"github.com/caogenwang/go-tiny-claw/internal/eval"
	"github.com/caogenwang/go-tiny-claw/internal/provider"
)

func main() {
	baseURLPtr := flag.String("base-url", "", "OpenAI 兼容端点；留空则读 CLAW_BASE_URL，再缺省为智谱")
	modelPtr := flag.String("model", "", "模型名；留空则读 CLAW_MODEL，再缺省为 glm-4.5-air")
	mock := flag.Bool("mock", false, "只运行固定离线 Harness 任务，输出 JSON，不解析模型端点")
	source := flag.String("source", "", "离线评测代码指纹（64 位十六进制 SHA-256）")
	turns := flag.Int("mock-turns", 16, "离线评测每任务轮数上限")
	flag.Parse()
	if flag.NArg() != 0 {
		log.Fatal("不支持位置参数")
	}
	if *mock {
		if raw, err := hex.DecodeString(*source); err != nil || len(raw) != 32 || *modelPtr != "" || *baseURLPtr != "" {
			log.Fatal("-mock 需要 -source SHA256，不能指定模型或端点")
		}
		report, err := eval.RunFixed(context.Background(), *source, *turns)
		if err != nil {
			log.Fatal(err)
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			log.Fatal(err)
		}
		if report.Summary.Passed != report.Summary.Total {
			os.Exit(1)
		}
		return
	}
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "source" || f.Name == "mock-turns" {
			log.Fatal("离线评测参数必须与 -mock 一起使用")
		}
	})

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
