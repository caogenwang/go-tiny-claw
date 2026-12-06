#!/usr/bin/env bash
# Create a new local development PostgreSQL installation, never adopt old data.
set -euo pipefail

fail() { printf '错误：%s\n' "$*" >&2; exit 2; }
usage() {
  printf '%s\n' \
    '用法：bash scripts/postgres-local.sh [--port 5432] [--image NAME]' \
    '创建 go-tiny-claw-postgres 与持久卷 go-tiny-claw-postgres-data。' \
    '仅发布到 127.0.0.1；创建 claw_dev/claw_app 与 claw_test/claw_test_app。' \
    '应用/测试账号为普通账号；开发时分别拥有自己的数据库和 claw schema。' \
    '密码独立随机生成，保存在 HOME 下新私有目录，不打印、不写入仓库。' \
    '已有同名容器或数据卷时停止；失败保留资源，不删除或自动重装。'
}

port=5432
image='m.daocloud.io/docker.io/library/postgres:17-bookworm'
container_name='go-tiny-claw-postgres'
volume_name='go-tiny-claw-postgres-data'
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

if [[ -n "${DOCKER_CONTEXT:-}" ]]; then
  endpoint=$(docker context inspect "$DOCKER_CONTEXT" --format '{{.Endpoints.docker.Host}}')
elif [[ -n "${DOCKER_HOST:-}" ]]; then
  endpoint=$DOCKER_HOST
else
  endpoint=$(docker context inspect --format '{{.Endpoints.docker.Host}}')
fi
[[ "$endpoint" == unix://* ]] || fail '仅支持本机 Unix socket Docker context；不自动切换或在远端安装'
docker info >/dev/null 2>&1 || fail '本机 Docker daemon 不可用'
container_names=$(docker ps -a --format '{{.Names}}')
while IFS= read -r name; do
  [[ "$name" != "$container_name" ]] || fail '同名容器已存在；不会覆盖、删除或采用'
done <<< "$container_names"
volume_names=$(docker volume ls --format '{{.Name}}')
while IFS= read -r name; do
  [[ "$name" != "$volume_name" ]] || fail '同名数据卷已存在；不会复用或清空'
done <<< "$volume_names"

python3 -I - "$port" <<'PY'
import socket
import sys
try:
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", int(sys.argv[1])))
except OSError:
    print("端口不可绑定；请检查占用或用 --port 指定其他端口。", file=sys.stderr)
    sys.exit(2)
PY

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
compose_file="$root/docker-compose.postgres.yml"
[[ -f "$compose_file" ]] || fail '缺少 docker-compose.postgres.yml'
printf '下载 PostgreSQL 镜像：%s\n' "$image"
docker pull "$image"

umask 077
secret_dir=$(mktemp -d "$HOME/claw-postgres-local.XXXXXX")
report_exit() {
  status=$?
  if (( status != 0 )); then
    printf '安装未完成；本次若已创建资源，均保留，不自动清理。私有凭证目录：%s\n' "$secret_dir" >&2
  fi
}
trap report_exit EXIT
python3 -I - "$secret_dir" "$port" <<'PY'
import os
from pathlib import Path
import secrets
import sys

root = Path(sys.argv[1])
port = int(sys.argv[2])

def create_file(name, content):
    fd = os.open(root / name, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as file:
        file.write(content)

create_file("admin-password", secrets.token_hex(32) + "\n")
for role, user, database in (
    ("dev", "claw_app", "claw_dev"),
    ("test", "claw_test_app", "claw_test"),
):
    password = secrets.token_hex(32)
    create_file(f"{role}-password", password + "\n")
    create_file(f"{role}-container.pgpass", f"127.0.0.1:5432:{database}:{user}:{password}\n")
    create_file(f"{role}-host.pgpass", f"127.0.0.1:{port}:{database}:{user}:{password}\n")
PY
printf '私有凭证目录（不打印密码）：%s\n' "$secret_dir"
export CLAW_POSTGRES_SECRETS_DIR="$secret_dir"
export CLAW_POSTGRES_PORT="$port"
export CLAW_POSTGRES_IMAGE="$image"
export CLAW_POSTGRES_INSTALLATION_ID="${secret_dir##*/}"
# Validate configuration without printing rendered environment/secrets.
docker compose --project-name go-tiny-claw-postgres --file "$compose_file" config --quiet

docker volume create --label "go-tiny-claw.postgres-installation=$CLAW_POSTGRES_INSTALLATION_ID" \
  "$volume_name" >/dev/null
volume_owner=$(docker volume inspect --format '{{ index .Labels "go-tiny-claw.postgres-installation" }}' "$volume_name")
[[ "$volume_owner" == "$CLAW_POSTGRES_INSTALLATION_ID" ]] || fail '数据卷归属不匹配，不会挂载'
docker compose --project-name go-tiny-claw-postgres --file "$compose_file" create --no-recreate
container_owner=$(docker container inspect --format '{{ index .Config.Labels "go-tiny-claw.postgres-installation" }}' "$container_name")
[[ "$container_owner" == "$CLAW_POSTGRES_INSTALLATION_ID" ]] || fail '容器归属不匹配，不会启动'
# App health cannot succeed until provisioning creates the app roles/databases.
docker compose --project-name go-tiny-claw-postgres --file "$compose_file" up --no-recreate --detach

python3 -I - "$container_name" "$secret_dir" <<'PY'
import base64
import hashlib
import hmac
from pathlib import Path
import secrets
import subprocess
import sys
import time

container = sys.argv[1]
root = Path(sys.argv[2])

def stop(message):
    print(message, file=sys.stderr)
    raise SystemExit(2)

# TCP readiness excludes the temporary initialization server (socket only).
# This is a startup gate, NOT authentication verification.
deadline = time.monotonic() + 240
while True:
    try:
        result = subprocess.run(
            ["docker", "exec", "--user", "postgres", container, "pg_isready",
             "--host=127.0.0.1", "--port=5432", "--username=postgres", "--dbname=postgres"],
            capture_output=True, text=True, timeout=8,
        )
    except (OSError, subprocess.TimeoutExpired):
        stop("无法执行 PostgreSQL 启动检查；资源保留。")
    if result.returncode == 0:
        break
    if time.monotonic() >= deadline:
        stop("PostgreSQL 未在 240 秒内就绪；资源保留，不自动删除或重装。")
    time.sleep(1)

# Pre-hash generated ASCII passwords: plaintext passwords never enter SQL/argv.
# Treat SCRAM verifiers as secrets too; never print provisioning error statements.
def scram_verifier(password):
    salt = secrets.token_bytes(16)
    salted = hashlib.pbkdf2_hmac("sha256", password.encode("ascii"), salt, 4096)
    client_key = hmac.new(salted, b"Client Key", hashlib.sha256).digest()
    stored_key = hashlib.sha256(client_key).digest()
    server_key = hmac.new(salted, b"Server Key", hashlib.sha256).digest()
    encode = lambda value: base64.b64encode(value).decode("ascii")
    return f"SCRAM-SHA-256$4096:{encode(salt)}${encode(stored_key)}:{encode(server_key)}"

try:
    dev_password = (root / "dev-password").read_text(encoding="utf-8").strip()
    test_password = (root / "test-password").read_text(encoding="utf-8").strip()
    if any(len(value) != 64 or any(c not in "0123456789abcdef" for c in value)
           for value in (dev_password, test_password)):
        stop("本次生成的凭证文件无效；不继续初始化。")
    dev_verifier = scram_verifier(dev_password)
    test_verifier = scram_verifier(test_password)
except (OSError, ValueError, UnicodeError):
    stop("无法安全读取本次生成的凭证；不继续初始化。")

admin_command = [
    "docker", "exec", "--interactive", "--user", "postgres", container,
    "psql", "--no-psqlrc", "--no-password", "--host=/var/run/postgresql",
    "--username=postgres", "--dbname=postgres", "--set=ON_ERROR_STOP=1",
    "--quiet", "--tuples-only", "--no-align",
]

def sql_call(command, sql, stage):
    try:
        result = subprocess.run(command, input=sql, capture_output=True, text=True, timeout=90)
    except (OSError, subprocess.TimeoutExpired):
        stop(f"{stage}无法完成；资源保留。")
    if result.returncode != 0:
        # Provisioning errors can contain verifier-bearing SQL. Keep them out of
        # terminal/chat output; do not echo raw subprocess exceptions or SQL.
        stop(f"{stage}失败；未输出可能含凭证的 SQL 错误，资源保留。")
    return result.stdout.strip()

# These logging settings apply only to this credential-provisioning connection.
# They prevent error/duration statement logging from publishing SCRAM verifiers.
provision_sql = f"""
SET log_statement = 'none';
SET log_min_error_statement = 'panic';
SET log_min_duration_statement = -1;
SET log_min_duration_sample = -1;
CREATE ROLE claw_app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD '{dev_verifier}';
CREATE ROLE claw_test_app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD '{test_verifier}';
CREATE DATABASE claw_dev OWNER claw_app ENCODING 'UTF8';
CREATE DATABASE claw_test OWNER claw_test_app ENCODING 'UTF8';
REVOKE ALL PRIVILEGES ON DATABASE claw_dev FROM PUBLIC;
REVOKE ALL PRIVILEGES ON DATABASE claw_test FROM PUBLIC;
REVOKE CONNECT, TEMPORARY ON DATABASE postgres FROM PUBLIC;
REVOKE CONNECT, TEMPORARY ON DATABASE template1 FROM PUBLIC;
\\connect claw_dev postgres
CREATE SCHEMA claw AUTHORIZATION claw_app;
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
ALTER ROLE claw_app IN DATABASE claw_dev SET search_path = claw, public;
\\connect claw_test postgres
CREATE SCHEMA claw AUTHORIZATION claw_test_app;
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
ALTER ROLE claw_test_app IN DATABASE claw_test SET search_path = claw, public;
"""
sql_call(admin_command, provision_sql, "创建隔离数据库与普通账号")
print("已创建开发库/测试库与独立普通账号；未创建业务表。")

for role, user, database in (
    ("dev", "claw_app", "claw_dev"),
    ("test", "claw_test_app", "claw_test"),
):
    command = [
        "docker", "exec", "--interactive", "--env",
        f"PGPASSFILE=/run/secrets/postgres_{role}_pgpass", container,
        "psql", "--no-psqlrc", "--no-password", "--host=127.0.0.1", "--port=5432",
        f"--username={user}", f"--dbname={database}", "--set=ON_ERROR_STOP=1",
        "--quiet", "--tuples-only", "--no-align",
    ]
    # Check schema DDL and writes in a rollback-only transaction; no probe table
    # remains after success. This is not a read-only test.
    output = sql_call(command, """
SELECT current_setting('server_version'), current_user, current_database(), current_schema();
BEGIN;
CREATE TABLE claw.__claw_install_probe (id integer);
INSERT INTO claw.__claw_install_probe VALUES (1);
SELECT count(*) FROM claw.__claw_install_probe;
ROLLBACK;
""", f"{user} TCP 认证、schema 和回滚事务验证")
    lines = output.splitlines()
    if len(lines) != 2 or lines[1] != "1":
        stop(f"{user} 事务验证未返回预期结果。")
    fields = lines[0].split("|")
    if len(fields) != 4 or fields[1:] != [user, database, "claw"]:
        stop(f"{user} 登录账号、数据库或 schema 不匹配。")
    print(f"验证成功：PostgreSQL {fields[0]}；账号 {user}；数据库 {database}；schema claw；探测表已回滚。")

privileges = sql_call(admin_command, """
SELECT rolname, rolsuper, rolcreatedb, rolcreaterole, rolreplication, rolbypassrls, rolcanlogin
FROM pg_roles WHERE rolname IN ('claw_app', 'claw_test_app') ORDER BY rolname;
SELECT has_database_privilege('claw_test_app', 'claw_dev', 'CONNECT'),
       has_database_privilege('claw_app', 'claw_test', 'CONNECT');
""", "开发/测试权限隔离验证")
if privileges.splitlines() != [
    "claw_app|f|f|f|f|f|t",
    "claw_test_app|f|f|f|f|f|t",
    "f|f",
]:
    stop("账号权限隔离未达到预期；不宣称安装验收成功。")
print("权限验证成功：应用/测试账号均非超级用户，不能连接对方数据库。")
PY

docker compose --project-name go-tiny-claw-postgres --file "$compose_file" \
  up --no-recreate --detach --wait --wait-timeout 240
python3 -I - "$port" <<'PY'
import socket
import sys
with socket.create_connection(("127.0.0.1", int(sys.argv[1])), timeout=5):
    print("宿主机发布端口 TCP 可达；宿主机客户端 SQL 登录尚未单独验证。")
PY
trap - EXIT
printf '\n本机 PostgreSQL 已启动：127.0.0.1:%s\n' "$port"
printf '开发库：claw_dev；账号：claw_app；schema：claw\n'
printf '测试库：claw_test；账号：claw_test_app；schema：claw\n'
printf '开发密码文件：%s/dev-password\n' "$secret_dir"
printf '测试密码文件：%s/test-password\n' "$secret_dir"
printf '管理密码文件：%s/admin-password（postgres 只用于管理，不用于应用）\n' "$secret_dir"
printf '宿主机 psql 的 PGPASSFILE：%s/dev-host.pgpass 或 test-host.pgpass\n' "$secret_dir"
printf '密码不输出，请勿贴到聊天或提交；容器 secrets 依赖该私有目录，请保留。\n'
printf '数据保存在独立持久卷；不自动删除、重建或重置密码。\n'
printf 'LISTEN/NOTIFY、重启持久化与 Go 集成仍需后续单独验收。\n'
