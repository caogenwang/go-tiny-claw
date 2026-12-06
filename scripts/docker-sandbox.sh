#!/usr/bin/env bash
# Run the entire agent in Docker. Never fall back to host execution.
set -euo pipefail

usage() {
  printf '%s\n' \
    '用法：' \
    '  bash scripts/docker-sandbox.sh build [--image NAME] [--version VERSION]' \
    '  bash scripts/docker-sandbox.sh run --workspace DIR [--image NAME]' \
    '    [--memory 1g] [--cpus 2] [--pids-limit 128] [--offline] [--dry-run] -- [claw 参数...]' \
    '  bash scripts/docker-sandbox.sh web --workspace DIR [--port 8787]' \
    '    [--name go-tiny-claw-web] [--image NAME] [--memory 1g] [--cpus 2]' \
    '    [--pids-limit 128] [--dry-run] -- [Web 参数...]' \
    'Web 后台运行，端口仅绑定宿主机 127.0.0.1；工作区为读写挂载。' \
    '修改会影响宿主机。不要挂载含凭证的目录。'
}

fail() { printf '错误：%s\n' "$*" >&2; exit 2; }
need_value() { [[ $# -ge 2 && -n "$2" ]] || fail "$1 缺少参数"; }
require_docker() {
  command -v docker >/dev/null 2>&1 || fail '找不到 docker，请安装 Docker 并启动 daemon'
  docker info >/dev/null 2>&1 || fail 'Docker daemon 不可用，请启动 Docker Desktop / Docker Engine'
}
print_command() {
  printf '执行：'
  printf ' %q' "$@"
  printf '\n'
}

[[ $# -gt 0 ]] || { usage; exit 2; }
action=$1
shift
case "$action" in
  -h|--help|help) usage; exit 0 ;;
  build|run|web) ;;
  *) fail "未知操作：$action" ;;
esac

image='go-tiny-claw:sandbox'
version='dev'
workspace=''
memory='1g'
cpus='2'
pids='128'
port='8787'
container_name='go-tiny-claw-web'
offline=false
dry_run=false
separator=false
while [[ $# -gt 0 ]]; do
  case "$1" in
    --image) need_value "$@"; image=$2; shift 2 ;;
    --version)
      [[ "$action" == build ]] || fail '--version 仅用于 build；claw 版本参数放在 -- 后'
      need_value "$@"; version=$2; shift 2 ;;
    --port|--name)
      [[ "$action" == web ]] || fail "$1 仅用于 web"
      need_value "$@"
      case "$1" in --port) port=$2 ;; --name) container_name=$2 ;; esac
      shift 2 ;;
    --workspace|--memory|--cpus|--pids-limit)
      [[ "$action" != build ]] || fail "$1 仅用于 run 或 web"
      need_value "$@"
      case "$1" in
        --workspace) workspace=$2 ;;
        --memory) memory=$2 ;;
        --cpus) cpus=$2 ;;
        --pids-limit) pids=$2 ;;
      esac
      shift 2 ;;
    --offline)
      [[ "$action" == run ]] || fail '--offline 仅用于 run；Web 需要 bridge 网络映射端口'
      offline=true; shift ;;
    --dry-run)
      [[ "$action" != build ]] || fail '--dry-run 仅用于 run 或 web'
      dry_run=true; shift ;;
    --) separator=true; shift; break ;;
    -h|--help) usage; exit 0 ;;
    *) fail "未知脚本参数：$1；claw 参数必须放在 -- 后" ;;
  esac
done
[[ -n "$image" && "$image" != -* && "$image" != *[[:space:]]* ]] || fail '镜像名不能为空或包含空白，也不能以 - 开头'

if [[ "$action" == build ]]; then
  [[ $# -eq 0 && "$separator" == false ]] || fail 'build 不接受 claw 参数'
  [[ "$version" =~ ^[a-zA-Z0-9._+-]+$ ]] || fail '版本号只能包含字母、数字、点、下划线、加减号'
  root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
  require_docker
  exec docker build --tag "$image" --build-arg "VERSION=$version" --file "$root/Dockerfile" "$root"
fi

[[ "$separator" == true ]] || fail "$action 需要 -- 分隔脚本参数和程序参数"
[[ -n "$workspace" ]] || fail '必须显式指定 --workspace，防止意外挂载宿主机目录'
[[ -d "$workspace" ]] || fail "工作区不存在或不是目录：$workspace"
workspace=$(cd -- "$workspace" && pwd -P)
[[ "$workspace" != / ]] || fail '禁止挂载宿主机根目录'
if [[ -n "${HOME:-}" && -d "$HOME" ]]; then
  host_home=$(cd -- "$HOME" && pwd -P)
  [[ "$workspace" != "$host_home" ]] || fail '禁止把整个宿主机 HOME 作为工作区挂载'
fi
case "$workspace" in
  *','*|*$'\n'*|*$'\r'*) fail '工作区路径不能包含逗号或换行（Docker mount 参数限制）' ;;
esac
[[ "$memory" =~ ^[1-9][0-9]*[bBkKmMgG]?$ ]] || fail '--memory 必须是正整数，可加 b/k/m/g 单位'
[[ "$cpus" =~ ^[0-9]+([.][0-9]+)?$ && "$cpus" =~ [1-9] ]] || fail '--cpus 必须大于 0'
[[ "$pids" =~ ^[1-9][0-9]*$ ]] || fail '--pids-limit 必须为正整数，不能取消 PID 限额'
if [[ "$action" == web ]]; then
  [[ "$port" =~ ^[1-9][0-9]{0,4}$ ]] && (( 10#$port <= 65535 )) || fail '--port 必须在 1 到 65535 之间'
  [[ "$container_name" =~ ^[a-zA-Z0-9][a-zA-Z0-9_.-]*$ ]] || fail '无效的容器名称'
fi
for arg in "$@"; do
  case "$arg" in
    -dir|--dir|-dir=*|--dir=*) fail '容器工作区固定为 /workspace，不能覆盖 -dir' ;;
    -addr|--addr|-addr=*|--addr=*)
      [[ "$action" != web ]] || fail 'Web 容器监听地址固定为 0.0.0.0:8787，请用 --port 设置宿主机端口' ;;
  esac
done
uid=$(id -u)
gid=$(id -g)
[[ "$uid" != 0 && "$gid" != 0 ]] || fail '请以非 root 且非 root 主组用户运行沙盒'

cmd=(docker run --rm --init --pull never
  --user "$uid:$gid"
  --read-only
  --cap-drop ALL
  --security-opt no-new-privileges=true
  --memory "$memory" --memory-swap "$memory"
  --cpus "$cpus" --pids-limit "$pids"
  --stop-timeout 10
  --workdir /workspace
  --mount "type=bind,source=$workspace,target=/workspace"
  --tmpfs /tmp:rw,nosuid,nodev,size=128m,mode=1777
  --tmpfs "/home/claw:rw,nosuid,nodev,size=128m,mode=0700,uid=$uid,gid=$gid"
  --env HOME=/home/claw
  --env NPM_CONFIG_CACHE=/home/claw/.npm)
if [[ "$action" == web ]]; then
  cmd+=(--detach --name "$container_name"
    --publish "127.0.0.1:$port:8787" --entrypoint /usr/local/bin/claw-web)
else
  cmd+=(--interactive)
  if [[ -t 0 && -t 1 ]]; then cmd+=(--tty); fi
fi
if [[ "$offline" == true ]]; then
  cmd+=(--network none)
else
  cmd+=(--network bridge --add-host host.docker.internal:host-gateway)
fi
# Forward only named model settings, never the whole host environment.
for name in CLAW_BASE_URL CLAW_MODEL CLAW_API_KEY ZHIPU_API_KEY; do
  if [[ -n "${!name:-}" ]]; then cmd+=(--env "$name"); fi
done
image_arg_index=${#cmd[@]}
cmd+=("$image" -dir /workspace)
if [[ "$action" == web ]]; then cmd+=(-addr 0.0.0.0:8787); fi
cmd+=("$@")
if [[ "$dry_run" == true ]]; then
  print_command "${cmd[@]}"
  exit 0
fi
require_docker
# Some image stores can list a tag while inspect-by-tag reports No such image.
# Only that error permits a fallback: match the exact local tag, verify its full
# ID, and use that ID in docker run. Never select a fuzzy/ambiguous match.
if image_inspect_output=$(docker image inspect --format '{{.Id}}' "$image" 2>&1); then
  :
else
  candidate_image_id=''
  image_id_conflict=false
  image_id_verified=false
  if [[ "$image_inspect_output" == *'No such image'* ]]; then
    lookup_image=$image
    if [[ "${image##*/}" != *:* ]]; then lookup_image="${image}:latest"; fi
    if image_list_output=$(docker image ls --no-trunc --filter "reference=$lookup_image" \
      --format '{{.Repository}}:{{.Tag}} {{.ID}}' 2>&1); then
      while read -r listed_ref listed_id; do
        [[ "$listed_ref" == "$lookup_image" ]] || continue
        if [[ -n "$candidate_image_id" && "$candidate_image_id" != "$listed_id" ]]; then
          image_id_conflict=true
        fi
        candidate_image_id=$listed_id
      done <<< "$image_list_output"
    else
      image_inspect_output+=$'\n'"$image_list_output"
    fi
    if [[ "$image_id_conflict" == false && "$candidate_image_id" =~ ^sha256:[0-9a-f]{64}$ ]]; then
      if id_inspect_output=$(docker image inspect --format '{{.Id}}' "$candidate_image_id" 2>&1); then
        image_id_verified=true
      else
        image_inspect_output+=$'\n'"$id_inspect_output"
      fi
    fi
  fi
  if [[ "$image_id_verified" == true ]]; then
    cmd[image_arg_index]="$candidate_image_id"
    printf '镜像标签查询失败，已精确匹配并验证本地 ID：%s → %s\n' "$image" "$candidate_image_id" >&2
  else
    printf '%s\n' "$image_inspect_output" >&2
    printf 'Docker 命令路径：%s\n' "$(command -v docker)" >&2
    docker_context=$(docker context show 2>/dev/null) || docker_context='无法读取'
    printf 'Docker context：%s\n' "$docker_context" >&2
    fail "本地镜像检查失败：${image}；请根据上方 Docker 原始错误核对镜像名称、context 和 daemon"
  fi
fi
printf '沙盒工作区（读写）：%s\n' "$workspace"
exec "${cmd[@]}"
