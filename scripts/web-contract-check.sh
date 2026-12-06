#!/usr/bin/env bash
# Validate milestone-A contract before its independent commit.
# Does not install dependencies, start services, stage files, commit or push.
set -euo pipefail

fail() { printf '错误：%s\n' "$*" >&2; exit 2; }
usage() {
  printf '%s\n' \
    '用法：bash scripts/web-contract-check.sh [--python PATH] [--contract-only]' \
    '需要 Go 工具链及装有 requirements-web-contract.txt 的独立 Python 环境。' \
    '校验 OpenAPI 3.1、案例和 Go 契约测试；默认还执行全量 test/race/vet。' \
    '只格式化 docs/web_contract_test.go，不修改其他 Go 文件。' \
    '--contract-only 跳过全量 Go 回归，不等于阶段已验收。' \
    '不安装依赖，不连接数据库/模型，不执行 Git 暂存、提交或推送。'
}

python_runner=python3
contract_only=false
while [[ $# -gt 0 ]]; do
  case "$1" in
    --python)
      [[ $# -ge 2 && -n "$2" && "$2" != -* ]] || fail '--python 缺少可执行路径'
      python_runner=$2
      shift 2 ;;
    --contract-only) contract_only=true; shift ;;
    -h|--help) usage; exit 0 ;;
    *) fail '未知参数，请使用 --help' ;;
  esac
done
command -v "$python_runner" >/dev/null 2>&1 || fail '找不到指定的 Python'
command -v go >/dev/null 2>&1 || fail '找不到 Go，请按 go.mod 准备工具链'
command -v gofmt >/dev/null 2>&1 || fail '找不到 gofmt'
command -v git >/dev/null 2>&1 || fail '找不到 Git'
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
[[ -f "$root/docs/web-openapi.json" && -f "$root/docs/web-contract-cases.json" && -f "$root/docs/web_contract_test.go" ]] \
  || fail '缺少 Web 契约产物'

printf '检查 OpenAPI 3.1（标准校验器）和严格 JSON：\n'
"$python_runner" -I - "$root" <<'PY'
from importlib.metadata import PackageNotFoundError, version
import json
from pathlib import Path
import sys

root = Path(sys.argv[1])
try:
    installed = version("openapi-spec-validator")
    if installed != "0.7.2":
        raise ValueError("请在独立虚拟环境安装 requirements-web-contract.txt 中的固定校验器版本")
    from openapi_spec_validator import validate_spec
except (ImportError, PackageNotFoundError, ValueError) as exc:
    print(f"校验器不可用：{exc}；不会把缺少依赖当成校验通过。", file=sys.stderr)
    sys.exit(2)

def unique_object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError(f"重复 JSON 字段：{key}")
        result[key] = value
    return result

def reject_constant(value):
    raise ValueError(f"不是标准 JSON 数值：{value}")

def read_json(path):
    with path.open(encoding="utf-8") as file:
        return json.load(file, object_pairs_hook=unique_object, parse_constant=reject_constant)

def local_refs_only(value):
    if isinstance(value, dict):
        for key in ("$ref", "$dynamicRef"):
            if key in value and (not isinstance(value[key], str) or not value[key].startswith("#/")):
                raise ValueError("本地契约不允许外部引用；校验不应访问网络")
        for child in value.values():
            local_refs_only(child)
    elif isinstance(value, list):
        for child in value:
            local_refs_only(child)

try:
    spec = read_json(root / "docs" / "web-openapi.json")
    cases = read_json(root / "docs" / "web-contract-cases.json")
    if not isinstance(spec, dict) or spec.get("openapi") != "3.1.0":
        raise ValueError("要求 OpenAPI 3.1.0 对象")
    if not isinstance(cases, dict) or not isinstance(cases.get("schema_cases"), list):
        raise ValueError("缺少契约正反案例")
    local_refs_only(spec)
    validate_spec(spec)
except Exception as exc:
    # Inputs are local, public contract artifacts, not credentials or raw server errors.
    print(f"OpenAPI/JSON 校验失败：{exc}", file=sys.stderr)
    sys.exit(1)
print(f"OpenAPI 3.1 标准校验与严格 JSON 解析通过（校验器 {installed}）。")
PY

printf '\n格式化本步契约测试并执行 Go 契约检查：\n'
gofmt -w "$root/docs/web_contract_test.go"
go -C "$root" test ./docs -count=1
if [[ "$contract_only" == false ]]; then
  printf '\n执行全量 Go test/race/vet（不代表真实数据库/模型集成）：\n'
  go -C "$root" test ./...
  go -C "$root" test -race ./...
  go -C "$root" vet ./...
else
  printf '\n已跳过全量 Go test/race/vet；本结果不等于阶段验收通过。\n'
fi
printf '\n检查本步相关文件的已跟踪差异格式：\n'
git -C "$root" diff --check -- \
  docs/00-design-constraints.md docs/web-api-contract.md docs/web-concurrency-plan.md \
  docs/web-openapi.json docs/web-contract-cases.json docs/web_contract_test.go \
  scripts/web-contract-check.sh requirements-web-contract.txt README.md TODO.md
printf '\n本次选择的检查完成；未执行数据库/浏览器/模型测试，也未提交推送。\n'
printf '提交前仍需检查工作树与暂存区，并单独选择本步变更；不混入 Docker/数据库安装文件。\n'
