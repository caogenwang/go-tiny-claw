package archtest

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// kernelFileManifest 是内核源文件基线：接入新业务时内核目录的 diff 必须为空（迁移判据 1）。
// 基线以「文件集合」表达：新增或删除内核文件都会让本测试失败，迫使改动者在业务 PR 里
// 显式更新这份清单——那时 diff 里就会出现内核改动，判据 1 被可见地违反，而不是悄悄发生。
//
// 只守「文件集合」，不守文件内容：正常的内核演进（改实现、加方法）不应被这里挡住，
// 它守的是「内核不会因为接业务而长出新的模块/文件」。
const kernelFileManifest = "kernel_files.txt"

// readKernelManifest 读取基线清单，返回相对路径集合。
func readKernelManifest(t *testing.T, root string) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "internal", "archtest", kernelFileManifest))
	if err != nil {
		t.Fatalf("读取内核文件基线失败: %v", err)
	}
	set := map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			set[filepath.ToSlash(line)] = true
		}
	}
	return set
}

// currentKernelFiles 扫描内核目录，返回当前非测试 .go 文件的相对路径集合。
func currentKernelFiles(t *testing.T, root string) map[string]bool {
	t.Helper()
	set := map[string]bool{}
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
			rel, err := filepath.Rel(root, filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			set[filepath.ToSlash(rel)] = true
		}
	}
	return set
}

// 迁移判据 1：接一个新业务，内核目录的文件集合不变（diff 为空）。
// 新增/删除内核文件必须同时更新 kernel_files.txt，让内核改动在业务 PR 里可见。
func TestKernelFileSetMatchesBaseline(t *testing.T) {
	root := repoRoot(t)
	want := readKernelManifest(t, root)
	got := currentKernelFiles(t, root)

	var added, removed []string
	for f := range got {
		if !want[f] {
			added = append(added, f)
		}
	}
	for f := range want {
		if !got[f] {
			removed = append(removed, f)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)

	if len(added) > 0 {
		t.Errorf("内核新增了文件（接业务不应改内核，判据 1）：%v\n"+
			"若这是合理的内核演进，请同时更新 internal/archtest/%s", added, kernelFileManifest)
	}
	if len(removed) > 0 {
		t.Errorf("内核删除了文件但基线未更新：%v\n"+
			"若这是合理的删除，请同时更新 internal/archtest/%s", removed, kernelFileManifest)
	}
}
