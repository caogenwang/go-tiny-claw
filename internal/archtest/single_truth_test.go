package archtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// singleTruthPackages 是允许构造 []schema.Message 的目录：只有会话包能拼装模型输入序列，
// 其余代码一律通过 DeriveMessages 取得（I2 单一真相）。
var singleTruthPackages = []string{
	"internal/session",
}

// isMessageSlice 判断 go/types 表达式是否是 []schema.Message（复合字面量或 make 的类型）。
func isMessageSlice(expr ast.Expr) bool {
	switch t := expr.(type) {
	case *ast.ArrayType:
		sel, ok := t.Elt.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Message" {
			return false
		}
		pkg, ok := sel.X.(*ast.Ident)
		return ok && pkg.Name == "schema"
	case *ast.SelectorExpr:
		// make 的第一个参数在部分写法里是 []schema.Message 的别名，这里不处理。
		return false
	}
	return false
}

// sliceLitOrMake 判断节点是否是 []schema.Message{...} 复合字面量或 make([]schema.Message, ...)。
func sliceLitOrMake(node ast.Node) bool {
	switch n := node.(type) {
	case *ast.CompositeLit:
		return isMessageSlice(n.Type)
	case *ast.CallExpr:
		fn, ok := n.Fun.(*ast.Ident)
		if !ok || fn.Name != "make" || len(n.Args) == 0 {
			return false
		}
		return isMessageSlice(n.Args[0])
	}
	return false
}

// allowedSingleTruth 判断文件是否位于允许构造消息序列的目录。
func allowedSingleTruth(root, file string) bool {
	for _, pkg := range singleTruthPackages {
		if strings.HasPrefix(file, filepath.Join(root, pkg)+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

// 迁移判据（I2 单一真相）：全仓只有会话包内部构造 []schema.Message，
// 其余代码构造模型输入必须走 DeriveMessages。违反时模型看到过的内容可能不在日志里。
func TestOnlySessionConstructsMessageSlices(t *testing.T) {
	root := repoRoot(t)
	fset := token.NewFileSet()

	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			// 跳过版本控制与产物目录。
			base := info.Name()
			if base == ".git" || base == "node_modules" || strings.HasPrefix(base, "_") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		if allowedSingleTruth(root, path) {
			return nil
		}
		parsed, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			if n == nil || !sliceLitOrMake(n) {
				return true
			}
			pos := fset.Position(n.Pos())
			t.Errorf("%s:%d 在会话包外构造 []schema.Message（I2：模型输入只由 DeriveMessages 产出）",
				rel(t, root, path), pos.Line)
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
