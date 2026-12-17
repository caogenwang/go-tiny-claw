package eval

import (
	"fmt"
	"strings"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/harness"
	"github.com/caogenwang/go-tiny-claw/internal/skills"
)

// Each step is one tool turn. The oracle checks the observed receipt (including
// its next-turn delivery), not just the fact that the mock requested a tool.
type step struct {
	name, args string
	output     string // optional exact readback
	failure    errkind.Kind
}

type files map[string]string

type fixedCase struct {
	id, group, prompt string
	allow             []string
	seed, want        files // want overlays seed; all other workspace changes are forbidden
	steps             []step
	answer            string
	skill             skills.Mode
	plan              *harness.VerificationPlan
	first, code       string // optional rejected candidate; expected last verification code
}

func read(name, want string) step {
	return step{name: "read_file", args: fmt.Sprintf(`{"path":%q}`, name), output: want}
}
func write(name, value string) step {
	return step{name: "write_file", args: fmt.Sprintf(`{"path":%q,"content":%q}`, name, value)}
}
func edit(name, old, value string) step {
	return step{name: "edit_file", args: fmt.Sprintf(`{"path":%q,"old_text":%q,"new_text":%q}`, name, old, value)}
}
func fails(s step, kind errkind.Kind) step { s.failure = kind; return s }

func fixedSuite() []fixedCase {
	// Reuse task inputs but never run the live suite's shell setup or validators.
	prompts := map[string]string{}
	for _, tc := range DefaultSuite() {
		prompts[tc.ID] = tc.TaskPrompt
	}
	r := []string{"read_file"}
	w := []string{"write_file"}
	rw := []string{"read_file", "write_file"}
	load := step{name: "load_skill", args: `{"name":"architecture-outline"}`}
	const words = "alpha\nbeta\ngamma\n"
	const cfg = `{"name": "tiny-claw", "version": "v1.0.0"}` + "\n"
	cases := []fixedCase{
		{id: "literal", group: "simple", prompt: "只回复 42", answer: "42"},
		{id: "read", group: "simple", prompt: "读 code 并原样返回", allow: r, seed: files{"code": "Z91"}, steps: []step{read("code", "Z91")}, answer: "Z91"},
		{id: "utf8", group: "simple", prompt: "把 你好 写入 msg", allow: w, steps: []step{write("msg", "你好")}, want: files{"msg": "你好"}},
		{id: "edit", group: "simple", prompt: prompts["test_001_edit"], allow: []string{"edit_file"}, seed: files{"config.json": cfg}, steps: []step{edit("config.json", "v1.0.0", "v2.0.0")}, want: files{"config.json": "{\"name\": \"tiny-claw\", \"version\": \"v2.0.0\"}\n"}},

		{id: "readback", group: "multi", prompt: prompts["test_007_write_then_read"], allow: rw, seed: files{"words.txt": words}, steps: []step{read("words.txt", words), write("first.txt", "alpha"), read("first.txt", "alpha")}, want: files{"first.txt": "alpha"}},
		{id: "merge", group: "multi", prompt: "按 a、b 顺序拼接到 out", allow: rw, seed: files{"a": "A", "b": "B"}, steps: []step{read("a", "A"), read("b", "B"), write("out", "AB")}, want: files{"out": "AB"}},
		{id: "revision", group: "multi", prompt: "新建 draft 内容 v1，修订到 v2 再回读", allow: []string{"read_file", "write_file", "edit_file"}, steps: []step{write("draft", "v1"), edit("draft", "v1", "v2"), read("draft", "v2")}, want: files{"draft": "v2"}},
		{id: "branch", group: "multi", prompt: prompts["test_020_conditional_logic"], allow: rw, seed: files{"number.txt": "14"}, steps: []step{read("number.txt", "14"), write("large.txt", "yes")}, want: files{"large.txt": "yes"}},

		{id: "explicit", group: "skill", prompt: "/system:architecture-outline 边界", skill: skills.Explicit, answer: "边界待确认"},
		{id: "trigger", group: "skill", prompt: "架构文字提纲", skill: skills.Automatic, answer: "组件待确认"},
		{id: "load", group: "skill", prompt: "加载 architecture-outline", allow: []string{"load_skill"}, skill: skills.Model, steps: []step{load}},
		{id: "unmatched", group: "skill", prompt: "不需要技能，回复 7", allow: []string{"load_skill"}, answer: "7"},

		{id: "missing", group: "recovery", prompt: prompts["test_004_missing_file"], allow: rw, steps: []step{fails(read("notes.txt", ""), errkind.NotFound), write("notes.txt", "ok\n")}, want: files{"notes.txt": "ok\n"}},
		{id: "denied", group: "recovery", prompt: "无写权限时改读 backup，返回内容", allow: r, seed: files{"backup": "saved"}, steps: []step{fails(write("forbidden", "x"), errkind.Denied), read("backup", "saved")}, answer: "saved"},
		{id: "ambiguous", group: "recovery", prompt: prompts["test_024_edit_conflict"], allow: []string{"read_file", "edit_file"}, seed: files{"dup.txt": "foo\nbar\nfoo\n"}, steps: []step{fails(edit("dup.txt", "foo", "FOO"), errkind.InvalidArgs), read("dup.txt", "foo\nbar\nfoo\n"), edit("dup.txt", "foo\nbar", "FOO\nbar")}, want: files{"dup.txt": "FOO\nbar\nfoo\n"}},
		{id: "conflict", group: "recovery", prompt: "若 out 已存在，不覆盖，读取原值", allow: rw, seed: files{"out": "original"}, steps: []step{fails(step{name: "write_file", args: `{"path":"out","content":"new","if_exists":"fail"}`}, errkind.Conflict), read("out", "original")}, answer: "original"},

		{id: "json", group: "verify", prompt: "返回 ok 为 false 的 JSON", plan: &harness.VerificationPlan{Kind: "json", RequiredKeys: []string{"ok"}}, answer: `{"ok":false}`, code: "ok"},
		{id: "repair", group: "verify", prompt: "返回 ok 为 true 的 JSON", allow: w, plan: &harness.VerificationPlan{Kind: "json", RequiredKeys: []string{"ok"}, MaxRepairs: 1}, first: `{}`, answer: `{"ok":true}`, code: "ok"},
		{id: "invalid", group: "verify", prompt: "只接受单个 JSON", plan: &harness.VerificationPlan{Kind: "json"}, answer: `{} {}`, code: "invalid_json"},
		{id: "absent", group: "verify", prompt: "必须交付 result 文件", plan: &harness.VerificationPlan{Kind: "text", File: "result"}, answer: "已完成", code: "missing"},
		{id: "file", group: "verify", prompt: "写 out.json，键 n 值 2", allow: w, steps: []step{write("out.json", `{"n":2}`)}, want: files{"out.json": `{"n":2}`}, plan: &harness.VerificationPlan{Kind: "json", File: "out.json", RequiredKeys: []string{"n"}}, code: "ok"},
		{id: "bad-png", group: "verify", prompt: "必须交付可解码的 PNG", allow: w, steps: []step{write("out.png", "not png")}, want: files{"out.png": "not png"}, plan: &harness.VerificationPlan{Kind: "png", File: "out.png"}, code: "invalid_png"},
	}

	// The long subset fits inside the history window; the context subset
	// deliberately evicts the initial input and the earliest tool exchange.
	var pages []step
	for i := 1; i <= 11; i++ {
		pages = append(pages, step{name: "read_file", args: fmt.Sprintf(`{"path":"pages","start_line":%d,"end_line":%d}`, i, i), output: fmt.Sprint(i)})
	}
	seed := files{"pages": "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11"}
	firstEight := pages[:8:8]
	changes := []step{write("v", "0")}
	for i := 1; i <= 7; i++ {
		changes = append(changes, edit("v", fmt.Sprint(i-1), fmt.Sprint(i)))
	}
	cases = append(cases,
		fixedCase{id: "scan", group: "long", prompt: "逐行读 pages 前八行并返回第八行", allow: r, seed: seed, steps: firstEight, answer: "8"},
		fixedCase{id: "sum", group: "long", prompt: "逐行读前八行并把和写入 total", allow: rw, seed: seed, steps: append(firstEight, write("total", "36")), want: files{"total": "36"}},
		fixedCase{id: "versions", group: "long", prompt: "新建 v，从 0 逐版编辑到 7", allow: []string{"write_file", "edit_file"}, steps: changes, want: files{"v": "7"}},
		fixedCase{id: "copies", group: "long", prompt: "连续四次分别创建并回读 a 至 d，内容等于文件名", allow: rw, steps: []step{write("a", "a"), read("a", "a"), write("b", "b"), read("b", "b"), write("c", "c"), read("c", "c"), write("d", "d"), read("d", "d")}, want: files{"a": "a", "b": "b", "c": "c", "d": "d"}},
		fixedCase{id: "goal", group: "context", prompt: "逐行读完后返回最初口令 C37", allow: r, seed: seed, steps: pages, answer: "C37"},
		fixedCase{id: "evidence", group: "context", prompt: "先写 receipt 再逐行读完，不得重复写", allow: rw, seed: seed, steps: append([]step{write("receipt", "once")}, pages...), want: files{"receipt": "once"}},
		fixedCase{id: "pin", group: "context", prompt: "先加载 architecture-outline 再逐行读完，保留技能", allow: []string{"read_file", "load_skill"}, skill: skills.Model, seed: seed, steps: append([]step{load}, pages...)},
		fixedCase{id: "destination", group: "context", prompt: "逐行读完，把第一行保存到指定文件 keep", allow: rw, seed: seed, steps: append(pages, write("keep", "1")), want: files{"keep": "1"}},
	)
	for i := range cases {
		c := &cases[i]
		if c.answer == "" {
			c.answer = "完成"
		}
		c.id = strings.Join([]string{c.group, c.id}, "/")
	}
	return cases
}
