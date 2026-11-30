package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
)

// ResolveInWorkDir 把模型给出的相对路径解析为 workDir 内的绝对路径。
//
// 模型产出的工具参数是外部输入，不能直接拼进文件系统调用：本函数拒绝绝对路径、
// 拒绝任何形式的越界（如 "../../etc/passwd"），并拒绝路径分量中的符号链接，
// 避免经由链接逃逸到工作区之外。
//
// 返回的路径一定位于 workDir 之内；目标及其父目录尚不存在时不报错，交由调用方创建。
func ResolveInWorkDir(workDir, p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errkind.Errorf(errkind.InvalidArgs, "路径不能为空")
	}
	if filepath.IsAbs(p) {
		return "", errkind.Errorf(errkind.InvalidArgs, "只接受相对工作区的路径，收到绝对路径: %s", p)
	}

	root, err := filepath.Abs(workDir)
	if err != nil {
		return "", errkind.Wrap(errkind.Internal, fmt.Errorf("解析工作区路径失败: %w", err))
	}
	full := filepath.Join(root, p)

	rel, err := filepath.Rel(root, full)
	if err != nil {
		return "", errkind.Errorf(errkind.InvalidArgs, "路径无法映射到工作区: %s", p)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errkind.Errorf(errkind.Denied, "路径越出工作区，已拒绝: %s", p)
	}

	if err := rejectSymlinkComponent(root, rel); err != nil {
		return "", err
	}
	return full, nil
}

// rejectSymlinkComponent 从工作区根开始逐级检查已存在的路径分量，遇到符号链接即拒绝。
// 逐级检查而不是只看最终目标，是因为中间目录的链接同样能把写入导向工作区外。
func rejectSymlinkComponent(root, rel string) error {
	current := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			// 该分量尚不存在：后续分量也不可能存在，交给调用方创建。
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errkind.Errorf(errkind.Denied, "路径包含符号链接，已拒绝: %s", rel)
		}
	}
	return nil
}
