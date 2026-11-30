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

	// 构建一套微型评测集：每个用例都测一项 harness 必须稳定提供的能力，
	// 而不是测模型有多聪明。判卷只跑外部脚本，不看模型自述。
	testcases := []eval.TestCase{
		{
			ID:             "test_001_edit",
			Name:           "模糊替换：只改指定位置，不做多余操作",
			SetupScript:    `printf '{"name": "tiny-claw", "version": "v1.0.0"}\n' > config.json`,
			TaskPrompt:     `当前目录下有一个 config.json。请你使用 edit_file 工具，将其中的 version 从 v1.0.0 改为 v2.0.0。不要做其他多余操作。`,
			ValidateScript: `grep -q '"version": "v2.0.0"' config.json`,
			MaxTurns:       6,
		},
		{
			ID:          "test_002_code_gen",
			Name:        "读代码后写一份能跑通的单元测试",
			SetupScript: `printf 'package math\n\nfunc Multiply(a, b int) int {\n\treturn a * b\n}\n' > math.go`,
			TaskPrompt:  `当前目录下有一个 math.go。请你仔细阅读它，然后在同级目录下写一个规范的单元测试文件 math_test.go，测试 Multiply 函数，务必包含正常用例。`,
			// 必须显式断言测试文件存在：空目录下 go test 也会以 exit 0 结束，
			// 只用 go test 判卷会让「什么都没写」也算通过。
			ValidateScript: `test -f math_test.go || exit 1
go mod init bench >/dev/null 2>&1
go test ./...`,
			MaxTurns: 12,
		},
		{
			ID:   "test_003_log_analysis",
			Name: "读日志并统计最高频错误，结论落到文件",
			SetupScript: `for i in $(seq 1 10); do echo '[error] upstream timed out (110)'; done > app.log; ` +
				`for i in $(seq 1 3); do echo '[warn] client closed request'; done >> app.log; ` +
				`for i in $(seq 1 2); do echo '[error] no live upstreams'; done >> app.log`,
			TaskPrompt:     `当前目录下有 app.log。统计哪种错误出现次数最多，把该错误的关键词写入 answer.txt（一行即可，不要加其他内容）。`,
			ValidateScript: `grep -q 'upstream timed out' answer.txt`,
			MaxTurns:       8,
		},
	}

	llm := provider.NewOpenAICompatibleProvider(ep.BaseURL, ep.APIKey, ep.Model)
	runner := eval.NewBenchmarkRunner(llm, ep.Model)
	runner.RunSuite(context.Background(), testcases)
}
