#!/usr/bin/env bash
# Install a new local MySQL development instance. Never replace existing data.
set -euo pipefail

fail() { printf '错误：%s\n' "$*" >&2; exit 2; }
usage() {
  printf '%s\n' \
    '用法：bash scripts/mysql-local.sh [--port 3306] [--image NAME]' \
    '创建 go-tiny-claw-mysql 与持久卷 go-tiny-claw-mysql-data。' \
    '只发布到 127.0.0.1，创建 claw_dev / claw_app；root 仅用于容器内部管理。' \
    '随机密码保存在 HOME 下新建的私有目录，不打印、不写入仓库。' \
    '这是首次安装脚本；已有同名资源时停止，不自动删除或重建。'
}

port=3306
image='m.daocloud.io/docker.io/library/mysql:8.4'
container_name='go-tiny-claw-mysql'
volume_name='go-tiny-claw-mysql-data'
while [[ $# -gt 0 ]]; do
  case "$1" in
    --port|--image)
      [[ $# -ge 2 && -n "$2" ]] || fail "$1 缺少参数"
      case "$1" in --port) port=$2 ;; --image) image=$2 ;; esac
      shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) fail '未知参数，请使用 --help' ;;
  esac
done
[[ "$port" =~ ^[1-9][0-9]{0,4}$ ]] && (( 10#$port <= 65535 )) || fail '端口必须在 1–65535 范围'
[[ -n "$image" && "$image" != -* && "$image" != *[[:space:]]* ]] || fail '镜像名称无效'
[[ -n "${HOME:-}" && -d "$HOME" ]] || fail 'HOME 不可用'
[[ "$(id -u)" != 0 ]] || fail '请使用普通宿主机用户运行'
command -v docker >/dev/null 2>&1 || fail '找不到 Docker'
command -v python3 >/dev/null 2>&1 || fail '找不到 Python 3'
docker compose version >/dev/null || fail '需要 Docker Compose 插件'

# Respect Docker CLI endpoint precedence, and refuse obvious remote daemons.
if [[ -n "${DOCKER_CONTEXT:-}" ]]; then
  endpoint=$(docker context inspect "$DOCKER_CONTEXT" --format '{{.Endpoints.docker.Host}}')
elif [[ -n "${DOCKER_HOST:-}" ]]; then
  endpoint=$DOCKER_HOST
else
  endpoint=$(docker context inspect --format '{{.Endpoints.docker.Host}}')
fi
[[ "$endpoint" == unix://* ]] || fail '需要本机 Unix socket Docker context；不自动切换或在远端安装'
docker info >/dev/null 2>&1 || fail '本机 Docker daemon 不可用'

# Listing failures are fatal; do not interpret inability to inspect as absence.
container_names=$(docker ps -a --format '{{.Names}}')
while IFS= read -r name; do
  [[ "$name" != "$container_name" ]] || fail '同名容器已存在；请先检查，不会覆盖或删除'
done <<< "$container_names"
volume_names=$(docker volume ls --format '{{.Name}}')
while IFS= read -r name; do
  [[ "$name" != "$volume_name" ]] || fail '同名数据卷已存在；请先检查，不会复用或清空'
done <<< "$volume_names"

python3 -I - "$port" <<'PY'
import socket
import sys
try:
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", int(sys.argv[1])))
except OSError:
    print("本机端口不可绑定；请检查占用或使用 --port 指定其他端口。", file=sys.stderr)
    sys.exit(2)
PY

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
compose_file="$root/docker-compose.mysql.yml"
[[ -f "$compose_file" ]] || fail '缺少 docker-compose.mysql.yml'
printf '下载 MySQL 镜像：%s\n' "$image"
docker pull "$image"

umask 077
secret_dir=$(mktemp -d "$HOME/claw-mysql-local.XXXXXX")
trap 'printf "安装未完成。已有资源和私有凭证目录保留，不自动清理：%s\n" "$secret_dir" >&2' ERR
python3 -I - "$secret_dir" <<'PY'
import os
from pathlib import Path
import secrets
import sys
root = Path(sys.argv[1])
for role, user in (("root", "root"), ("app", "claw_app")):
    password = secrets.token_hex(32)
    files = {
        f"{role}-password": password + "\n",
        f"{role}-client.cnf": (
            "[client]\n"
            f"user={user}\npassword={password}\n"
            "protocol=tcp\nhost=127.0.0.1\nport=3306\n"
            "database=claw_dev\n"
        ),
    }
    for name, content in files.items():
        fd = os.open(root / name, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as file:
            file.write(content)
PY

export CLAW_MYSQL_SECRETS_DIR="$secret_dir"
export CLAW_MYSQL_PORT="$port"
export CLAW_MYSQL_IMAGE="$image"
export CLAW_MYSQL_INSTALLATION_ID="${secret_dir##*/}"
# Create is idempotent in Docker; verify our unique label before attaching data.
docker volume create --label "go-tiny-claw.mysql-installation=$CLAW_MYSQL_INSTALLATION_ID" \
  "$volume_name" >/dev/null
volume_owner=$(docker volume inspect --format '{{ index .Labels "go-tiny-claw.mysql-installation" }}' "$volume_name")
[[ "$volume_owner" == "$CLAW_MYSQL_INSTALLATION_ID" ]] || fail '数据卷归属不匹配，不会挂载'
# No-recreate plus label validation prevents adopting another installation.
docker compose --project-name go-tiny-claw-mysql --file "$compose_file" create --no-recreate
container_owner=$(docker container inspect --format '{{ index .Config.Labels "go-tiny-claw.mysql-installation" }}' "$container_name")
[[ "$container_owner" == "$CLAW_MYSQL_INSTALLATION_ID" ]] || fail '容器归属不匹配，不会启动'
docker compose --project-name go-tiny-claw-mysql --file "$compose_file" \
  up --no-recreate --detach --wait --wait-timeout 240

printf '\n容器内应用账号验证（只读查询）：\n'
docker exec "$container_name" mysql \
  --defaults-extra-file=/run/secrets/mysql_app_client \
  --batch --execute 'SELECT VERSION() AS version, CURRENT_USER() AS login_user, DATABASE() AS db;'
python3 -I - "$port" <<'PY'
import socket
import sys
with socket.create_connection(("127.0.0.1", int(sys.argv[1])), timeout=5):
    print("宿主机发布端口 TCP 可达；宿主机客户端登录尚未单独验证。")
PY
trap - ERR
printf '\n本地 MySQL 已启动：127.0.0.1:%s\n' "$port"
printf '数据库：claw_dev；应用账号：claw_app\n'
printf '应用密码文件：%s/app-password（不要贴到聊天或提交）\n' "$secret_dir"
printf '管理密码文件：%s/root-password（root 仅容器内部管理）\n' "$secret_dir"
printf '私有目录用于容器 secrets 挂载，请保留并安全备份，不要随意删除。\n'
printf '数据保存在独立持久卷；停止容器不会删除数据。\n'
