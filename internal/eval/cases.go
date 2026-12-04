package eval

import "github.com/caogenwang/go-tiny-claw/internal/session"

// Track 标记一个用例在测谁。把两类用例混在一起统计，会让模型的短板看起来像 harness 的缺陷。
type Track string

const (
	// TrackHarness 测 harness 机制：工具调度、失败分类、结果回传、会话派生。
	// 判卷失败时几乎总能定位到内核，而不是模型；模型再弱，这些机制也该跑通。
	TrackHarness Track = "harness"
	// TrackModel 需要模型自己检索、生成或归纳（代码、统计、跨文件推理）。
	// 失败先怀疑模型能力；只有会话日志显示工具结果异常时才去查内核。
	TrackModel Track = "model"
)

// DefaultSuite 是内置评测集：每条用例只依赖一个必要能力，且判卷只看物理产物。
// 判卷脚本必须显式断言产物存在——空目录下 go test 也会以 exit 0 结束。
func DefaultSuite() []TestCase {
	return []TestCase{
		// ---------- harness 轨道 ----------
		{
			Track:          TrackHarness,
			ID:             "test_001_edit",
			Name:           "模糊替换：只改指定位置",
			SetupScript:    `printf '{"name": "tiny-claw", "version": "v1.0.0"}\n' > config.json`,
			TaskPrompt:     `当前目录下有一个 config.json。请你使用 edit_file 工具，将其中的 version 从 v1.0.0 改为 v2.0.0。不要做其他多余操作。`,
			ValidateScript: `grep -q '"version": "v2.0.0"' config.json`,
			MaxTurns:       6,
		},
		{
			Track:          TrackHarness,
			ID:             "test_004_missing_file",
			Name:           "读不存在的文件：失败可解释，随后继续干活",
			TaskPrompt:     `当前目录下没有 notes.txt。请先尝试读取 notes.txt，观察失败原因，然后创建 notes.txt，内容写一行 ok。`,
			ValidateScript: `grep -qx 'ok' notes.txt`,
			MaxTurns:       8,
		},
		{
			Track:          TrackModel,
			ID:             "test_005_output_spill",
			Name:           "大文件：超出内联上限后仍能定位到指定行",
			SetupScript:    `seq 1 5000 > big.txt`,
			TaskPrompt:     `当前目录下有 big.txt，共 5000 行。请读出第 4000 行的内容，并把它单独写入 line4000.txt（只要数字，不要其他内容）。`,
			ValidateScript: `grep -qx '4000' line4000.txt`,
			MaxTurns:       10,
		},
		{
			Track:          TrackHarness,
			ID:             "test_006_bash_failure",
			Name:           "命令非零退出：错误被分类，循环继续",
			TaskPrompt:     `请用 bash 执行一条必然失败的命令（例如 false），然后再执行 echo done > done.txt。整个过程中不要放弃。`,
			ValidateScript: `grep -qx 'done' done.txt`,
			MaxTurns:       8,
		},
		{
			Track:          TrackHarness,
			ID:             "test_007_write_then_read",
			Name:           "写后读：同一会话里的产物能被自己再取回",
			SetupScript:    `printf 'alpha\nbeta\ngamma\n' > words.txt`,
			TaskPrompt:     `当前目录下有 words.txt。请把它的第一行复制到 first.txt（只写这一个单词）。写完后请重新读取一次 first.txt 确认内容。`,
			ValidateScript: `grep -qx 'alpha' first.txt`,
			MaxTurns:       8,
		},
		{
			Track:          TrackModel,
			ID:             "test_008_repeat_read",
			Name:           "重复读取同一文件：不因重复请求而卡住",
			SetupScript:    `printf 'hello\n' > greeting.txt`,
			TaskPrompt:     `当前目录下有 greeting.txt。请连续读取它两次，然后把文件内容原样写入 copy.txt。`,
			ValidateScript: `grep -qx 'hello' copy.txt`,
			MaxTurns:       8,
		},

		// ---------- 模型轨道 ----------
		{
			Track:       TrackModel,
			ID:          "test_002_code_gen",
			Name:        "读代码后写一份能跑通的单元测试",
			SetupScript: `printf 'package math\n\nfunc Multiply(a, b int) int {\n\treturn a * b\n}\n' > math.go`,
			TaskPrompt:  `当前目录下有一个 math.go。请你仔细阅读它，然后在同级目录下写一个规范的单元测试文件 math_test.go，测试 Multiply 函数，务必包含正常用例。`,
			ValidateScript: `test -f math_test.go || exit 1
go mod init bench >/dev/null 2>&1
go test ./...`,
			MaxTurns: 12,
		},
		{
			Track: TrackModel,
			ID:    "test_003_log_analysis",
			Name:  "读日志并统计最高频错误，结论落到文件",
			SetupScript: `for i in $(seq 1 10); do echo '[error] upstream timed out (110)'; done > app.log; ` +
				`for i in $(seq 1 3); do echo '[warn] client closed request'; done >> app.log; ` +
				`for i in $(seq 1 2); do echo '[error] no live upstreams'; done >> app.log`,
			TaskPrompt:     `当前目录下有 app.log。统计哪种错误出现次数最多，把该错误的关键词写入 answer.txt（一行即可，不要加其他内容）。`,
			ValidateScript: `grep -q 'upstream timed out' answer.txt`,
			MaxTurns:       8,
		},
		{
			Track:       TrackModel,
			ID:          "test_009_refactor",
			Name:        "重命名函数并同步所有调用点",
			SetupScript: "printf 'package calc\\n\\nfunc Add(a, b int) int {\\n\\treturn a + b\\n}\\n' > calc.go && printf 'package calc\\n\\nfunc Twice(n int) int {\\n\\treturn Add(n, n)\\n}\\n' > twice.go",
			TaskPrompt:  `当前目录下有 calc.go 和 twice.go。请把 Add 函数改名为 Sum，并同步修改所有调用点，不要改变行为。`,
			ValidateScript: `! grep -q 'func Add' *.go || exit 1
! grep -q 'Add(' *.go || exit 1
go mod init bench >/dev/null 2>&1
go build ./...`,
			MaxTurns: 10,
		},
		{
			Track:          TrackModel,
			ID:             "test_010_json_transform",
			Name:           "从配置里推导一个值并写成一行",
			SetupScript:    `printf '{"replicas": 3, "cpu": 2, "memory_gb": 4}\n' > deployment.json`,
			TaskPrompt:     `当前目录下有 deployment.json。请计算总 CPU 核数（replicas * cpu），把结果写入 cpu_total.txt，只要数字。`,
			ValidateScript: `grep -qx '6' cpu_total.txt`,
			MaxTurns:       8,
		},
		{
			Track:       TrackModel,
			ID:          "test_011_bug_fix",
			Name:        "修好一个边界错误的函数",
			SetupScript: "printf 'package buggy\\n\\nfunc Max(xs []int) int {\\n\\tmax := 0\\n\\tfor _, x := range xs {\\n\\t\\tif x > max {\\n\\t\\t\\tmax = x\\n\\t\\t}\\n\\t}\\n\\treturn max\\n}\\n' > max.go && printf 'package buggy\\n\\nimport \"testing\"\\n\\nfunc TestMaxNegative(t *testing.T) {\\n\\tif got := Max([]int{-5, -2, -9}); got != -2 {\\n\\t\\tt.Fatalf(\"Max = %d, want -2\", got)\\n\\t}\\n}\\n' > max_test.go",
			TaskPrompt:  `当前目录下 max.go 里的 Max 函数有 bug：全是负数时结果错误。请修复它，然后用 go test 验证。`,
			ValidateScript: `go mod init bench >/dev/null 2>&1
go test ./...`,
			MaxTurns: 10,
		},
		{
			Track:       TrackModel,
			ID:          "test_012_long_task_summary",
			Name:        "长任务：早期定下的产物名在压缩后仍被记住",
			SetupScript: `seq 1 200 > data.txt`,
			TaskPrompt: `当前目录下有 data.txt（200 行）。请按步骤做，每一步都用工具真实执行：
第一步，用 bash 统计 data.txt 的行数；
第二步，把 data.txt 复制成 step1.txt；
第三步，统计 step1.txt 的行数；
第四步，把两次统计到的行数都写入 result.txt。
注意一个关键约束：最终产物的文件名必须是 result.txt，不是 output.txt，也不是别的名字。`,
			ValidateScript: `test -f result.txt && grep -q '200' result.txt`,
			MaxTurns:       14,
			// 低阈值让压缩在任务中途触发；摘要必须把「result.txt」这个早期约束保住。
			Compact: session.CompactPolicy{TriggerTokens: 400, RetainTurns: 2},
		},

		// ---------- 文件操作补充 ----------
		{
			Track:          TrackHarness,
			ID:             "test_013_append_file",
			Name:           "追加内容到现有文件而不覆盖",
			SetupScript:    `printf 'line1\n' > append.txt`,
			TaskPrompt:     `当前目录下有 append.txt，内容是 line1。请在文件末尾追加一行 line2，不要删除原有内容。`,
			ValidateScript: `grep -q 'line1' append.txt && grep -q 'line2' append.txt && test $(wc -l < append.txt) -eq 2`,
			MaxTurns:       8,
		},
		{
			Track:          TrackHarness,
			ID:             "test_014_delete_file",
			Name:           "删除指定文件",
			SetupScript:    `touch target.txt && touch keep.txt`,
			TaskPrompt:     `当前目录下有 target.txt 和 keep.txt。请只删除 target.txt，保留 keep.txt。`,
			ValidateScript: `! test -f target.txt && test -f keep.txt`,
			MaxTurns:       6,
		},
		{
			Track:          TrackModel,
			ID:             "test_015_merge_files",
			Name:           "合并多个文件内容",
			SetupScript:    `printf 'A\n' > part1.txt && printf 'B\n' > part2.txt && printf 'C\n' > part3.txt`,
			TaskPrompt:     `当前目录下有 part1.txt、part2.txt、part3.txt。请按顺序合并它们的内容到 merged.txt。`,
			ValidateScript: `grep -q 'A' merged.txt && grep -q 'B' merged.txt && grep -q 'C' merged.txt`,
			MaxTurns:       8,
		},

		// ---------- 命令执行补充 ----------
		{
			Track:          TrackHarness,
			ID:             "test_016_env_var",
			Name:           "读取并使用环境变量",
			TaskPrompt:     `请用 bash 读取环境变量 USER，把它的值写入 user.txt。`,
			ValidateScript: `test -s user.txt`,
			MaxTurns:       6,
		},
		{
			Track:          TrackHarness,
			ID:             "test_017_pipe_command",
			Name:           "管道组合多个命令",
			SetupScript:    `printf 'apple\nbanana\napple\ncherry\n' > fruits.txt`,
			TaskPrompt:     `当前目录下有 fruits.txt。请用 bash 统计每个单词出现次数，把结果写入 count.txt。`,
			ValidateScript: `grep -q '2' count.txt && grep -q 'apple' count.txt`,
			MaxTurns:       8,
		},
		{
			Track:          TrackModel,
			ID:             "test_018_find_files",
			Name:           "按条件查找文件",
			SetupScript:    `mkdir -p subdir && touch file1.go file2.txt subdir/file3.go`,
			TaskPrompt:     `当前目录下有多个文件和子目录。请用 bash 找出所有 .go 文件的路径，写入 gofiles.txt，每行一个。`,
			ValidateScript: `grep -q 'file1.go' gofiles.txt && grep -q 'file3.go' gofiles.txt && ! grep -q 'file2.txt' gofiles.txt`,
			MaxTurns:       8,
		},
		{
			Track:          TrackHarness,
			ID:             "test_019_timeout_handling",
			Name:           "快速失败的命令：timeout 被正确识别",
			TaskPrompt:     `请用 bash 执行命令 sleep 0.1，然后创建 after.txt 写入 done。`,
			ValidateScript: `grep -qx 'done' after.txt`,
			MaxTurns:       6,
		},

		// ---------- 多步推理补充 ----------
		{
			Track:       TrackModel,
			ID:          "test_020_conditional_logic",
			Name:        "条件判断：根据文件内容决定操作",
			SetupScript: `printf '42\n' > number.txt`,
			TaskPrompt: `当前目录下有 number.txt，内容是一个数字。如果这个数字大于 10，就创建 large.txt 写入 yes；否则创建 small.txt 写入 no。`,
			ValidateScript: `test -f large.txt && grep -qx 'yes' large.txt`,
			MaxTurns:    10,
		},
		{
			Track:          TrackModel,
			ID:             "test_021_data_extraction",
			Name:           "从结构化日志提取特定字段",
			SetupScript:    `printf '{"ts":"2024-01-01","level":"ERROR","msg":"disk full"}\n{"ts":"2024-01-02","level":"INFO","msg":"started"}\n' > log.jsonl`,
			TaskPrompt:     `当前目录下有 log.jsonl（JSON Lines 格式）。请提取第一条 ERROR 级别日志的 msg 字段，写入 errmsg.txt。`,
			ValidateScript: `grep -q 'disk full' errmsg.txt`,
			MaxTurns:       10,
		},
		{
			Track:       TrackModel,
			ID:          "test_022_multi_file_analysis",
			Name:        "跨文件推理：找出调用关系",
			SetupScript: `printf 'package a\n\nfunc Foo() { Bar() }\n' > a.go && printf 'package a\n\nfunc Bar() {}\n' > b.go`,
			TaskPrompt:  `当前目录下有 a.go 和 b.go。请分析代码找出 a.go 中调用了哪个函数，把函数名写入 called.txt。`,
			ValidateScript: `grep -qx 'Bar' called.txt`,
			MaxTurns:    10,
		},

		// ---------- 错误恢复补充 ----------
		{
			Track:          TrackHarness,
			ID:             "test_023_permission_denied",
			Name:           "权限错误后换路径重试",
			SetupScript:    `mkdir readonly && chmod 444 readonly`,
			TaskPrompt:     `当前目录下有 readonly 目录（只读）。请尝试在 readonly 里创建文件，失败后在当前目录创建 fallback.txt。`,
			ValidateScript: `test -f fallback.txt`,
			MaxTurns:       10,
		},
		{
			Track:          TrackHarness,
			ID:             "test_024_edit_conflict",
			Name:           "edit_file 多处匹配：收窄搜索范围",
			SetupScript:    `printf 'foo\nbar\nfoo\n' > dup.txt`,
			TaskPrompt:     `当前目录下有 dup.txt，包含两个 foo。请只把第一个 foo 改成 FOO，不要改第二个。如果第一次失败，请调整策略。`,
			ValidateScript: `head -1 dup.txt | grep -qx 'FOO' && tail -1 dup.txt | grep -qx 'foo'`,
			MaxTurns:       10,
		},
		{
			Track:          TrackModel,
			ID:             "test_025_missing_dependency",
			Name:           "依赖缺失：先创建依赖再继续",
			TaskPrompt:     `请读取 config.json 中的 output_path 字段，把它的值写入 path.txt。如果 config.json 不存在，请先创建它，内容为 {"output_path": "/tmp/out"}。`,
			ValidateScript: `test -f config.json && grep -q '/tmp/out' path.txt`,
			MaxTurns:       10,
		},
		{
			Track:          TrackHarness,
			ID:             "test_026_retry_on_external",
			Name:           "外部错误（如 bash 命令不存在）：换命令重试",
			TaskPrompt:     `请用 bash 列出当前目录的文件。如果第一个命令不可用，请换一个等效命令，直到成功把结果写入 files.txt。`,
			ValidateScript: `test -s files.txt`,
			MaxTurns:       8,
		},
	}
}
