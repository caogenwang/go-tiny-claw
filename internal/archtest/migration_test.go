// Package archtest 用静态检查守住「换业务不改内核」的迁移判据。
//
// 判据是「可测」的，不靠感觉：内核源码里搜不到业务词汇、不导入业务包，
// 运行参数里没有业务字段。任何一条被破坏，说明业务词汇渗进了内核（I6）。
package archtest

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/harness"
)

// kernelPackages 是内核目录。业务只能通过三个注册点接入，这些目录里不允许出现
// 业务词汇，也不允许导入业务入口或连接器。
// 评测工具和业务包（例如 internal/eval、internal/feishu、internal/travel）不属于内核。
var kernelPackages = []string{
	"internal/business",
	"internal/context",
	"internal/engine",
	"internal/errkind",
	"internal/harness",
	"internal/observability",
	"internal/policy",
	"internal/provider",
	"internal/provider/image",
	"internal/schema",
	"internal/session",
	"internal/skills",
	"internal/tools",
}

// businessVocabulary 是业务词汇。内核不认识它们；认识它们的是业务。
var businessVocabulary = []string{"运维", "工单", "报告", "飞书", "lark", "feishu", "值班", "告警", "酒店", "报销", "差旅"}

var (
	camelBoundary   = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	acronymBoundary = regexp.MustCompile(`([A-Z])([A-Z][a-z])`)
	travelWord      = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(hotels?|expenses?|reimbursements?)(?:$|[^a-z0-9])`)
)

// travelVocabulary matches words in prose and components of snake_case and CamelCase names.
func travelVocabulary(text string) string {
	text = acronymBoundary.ReplaceAllString(text, `${1} ${2}`)
	text = camelBoundary.ReplaceAllString(text, `${1} ${2}`)
	if m := travelWord.FindStringSubmatch(text); m != nil {
		return m[1]
	}
	return ""
}

func forbiddenBusinessImport(path string) bool {
	const travel = "github.com/caogenwang/go-tiny-claw/internal/travel"
	return strings.HasSuffix(path, "/internal/feishu") || path == travel || strings.HasPrefix(path, travel+"/")
}

func TestForbiddenBusinessImportBoundaries(t *testing.T) {
	const module = "github.com/caogenwang/go-tiny-claw/"
	for _, tt := range []struct {
		path string
		want bool
	}{
		{module + "internal/feishu", true},
		{module + "internal/travel", true},
		{module + "internal/travel/hotel", true},
		{module + "internal/travel/expense/fixture", true},
		{module + "internal/travelkit", false},
		{module + "internal/travel_demo/hotel", false},
		{module + "internal/tools", false},
		{"example.com/independent/internal/travel", false},
	} {
		t.Run(tt.path, func(t *testing.T) {
			if got := forbiddenBusinessImport(tt.path); got != tt.want {
				t.Fatalf("forbiddenBusinessImport(%q) = %v, want %v", tt.path, got, tt.want)
			}
		})
	}
}

func TestTravelVocabularyBoundaries(t *testing.T) {
	for _, tt := range []struct{ text, want string }{
		{"return a hotel offer", "hotel"},
		{"get_expense_status", "expense"},
		{"getExpenseStatus", "Expense"},
		{"OCRReimbursementRules", "Reimbursement"},
		{"available HOTELS", "HOTELS"},
		{"hotelier", ""},
		{"ExpensiveOperation", ""},
		{"myreimbursementsystem", ""},
	} {
		t.Run(tt.text, func(t *testing.T) {
			if got := travelVocabulary(tt.text); got != tt.want {
				t.Fatalf("travelVocabulary(%q) = %q, want %q", tt.text, got, tt.want)
			}
		})
	}
}

// repoRoot 从测试文件位置回推仓库根目录。
func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("无法定位测试文件")
	}
	// internal/archtest/migration_test.go → 仓库根
	return filepath.Dir(filepath.Dir(filepath.Dir(file)))
}

// kernelSourceFiles 返回内核目录下的非测试 .go 文件。
func kernelSourceFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	for _, pkg := range kernelPackages {
		dir := filepath.Join(root, pkg)
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("读取内核目录 %s: %v", pkg, err)
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			files = append(files, filepath.Join(dir, name))
		}
	}
	return files
}

// rel 返回相对仓库根的路径，便于失败信息定位。
func rel(t *testing.T, root, file string) string {
	t.Helper()
	r, err := filepath.Rel(root, file)
	if err != nil {
		return file
	}
	return r
}

// 迁移判据 2：内核源码里搜不到业务词汇。
func TestKernelHasNoBusinessVocabulary(t *testing.T) {
	root := repoRoot(t)
	for _, file := range kernelSourceFiles(t, root) {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		for _, word := range businessVocabulary {
			if strings.Contains(text, word) {
				t.Errorf("%s 含业务词汇 %q", rel(t, root, file), word)
			}
		}
		if word := travelVocabulary(text); word != "" {
			t.Errorf("%s 含业务词汇 %q", rel(t, root, file), word)
		}
	}
}

// 迁移判据 2、6：内核不导入业务包。
func TestKernelImportsNoBusinessPackages(t *testing.T) {
	root := repoRoot(t)
	assertNoBusinessImports(t, root, kernelSourceFiles(t, root))
}

// The platform exposes generic seams. Only the application assembly may bind
// them to a concrete business adapter.
func TestPlatformImportsNoBusinessPackages(t *testing.T) {
	root := repoRoot(t)
	var files []string
	if err := filepath.WalkDir(filepath.Join(root, "internal/platform"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && entry.Name() == "testdata" {
			return filepath.SkipDir
		}
		if !entry.IsDir() && strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			files = append(files, path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	assertNoBusinessImports(t, root, files)
}

func assertNoBusinessImports(t *testing.T, root string, files []string) {
	t.Helper()
	fset := token.NewFileSet()
	for _, file := range files {
		parsed, err := parser.ParseFile(fset, file, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("解析 %s: %v", file, err)
		}
		for _, imp := range parsed.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatalf("解析 %s 的导入路径 %s: %v", rel(t, root, file), imp.Path.Value, err)
			}
			if forbiddenBusinessImport(path) {
				t.Errorf("%s 导入了业务包 %q", rel(t, root, file), path)
			}
		}
	}
}

// 迁移判据 4：内核的运行参数里没有业务字段——下掉一个业务不需要给内核加 flag。
func TestHarnessOptionsHaveNoBusinessFields(t *testing.T) {
	typ := reflect.TypeOf(harness.Options{})
	for i := 0; i < typ.NumField(); i++ {
		name := typ.Field(i).Name
		lower := strings.ToLower(name)
		for _, word := range businessVocabulary {
			if strings.Contains(lower, strings.ToLower(word)) {
				t.Errorf("harness.Options 字段 %q 含业务词汇 %q", name, word)
			}
		}
		if word := travelVocabulary(name); word != "" {
			t.Errorf("harness.Options 字段 %q 含业务词汇 %q", name, word)
		}
	}
}
