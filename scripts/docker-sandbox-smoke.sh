#!/usr/bin/env bash
# Integration checks only: needs a local Docker daemon and a built image, not an LLM.
set -euo pipefail
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
image=${1:-go-tiny-claw:sandbox}
[[ $# -le 1 ]] || { printf '用法：bash scripts/docker-sandbox-smoke.sh [IMAGE]\n' >&2; exit 2; }
command -v docker >/dev/null 2>&1 || { printf '找不到 docker\n' >&2; exit 1; }
docker info >/dev/null 2>&1 || { printf 'Docker daemon 不可用\n' >&2; exit 1; }
uid=$(id -u)
gid=$(id -g)
[[ "$uid" != 0 && "$gid" != 0 ]] || { printf '请以非 root 用户运行测试\n' >&2; exit 1; }
# Only this script's freshly created directory/container may be removed.
test_dir=$(mktemp -d)
test_dir=$(cd -- "$test_dir" && pwd -P)
container="claw-sandbox-smoke-$(basename -- "$test_dir" | tr '[:upper:].' '[:lower:]-')-$$"
cleanup() {
  # The CID file is written only after Docker creates our container. Never
  # delete an unrelated pre-existing container on a name collision.
  if [[ -s "$test_dir/container.id" ]]; then
    docker rm -f "$(< "$test_dir/container.id")" >/dev/null 2>&1 || true
  fi
  rm -rf -- "$test_dir"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
mkdir "$test_dir/workspace"
printf '宿主机独有文件\n' > "$test_dir/host-only.txt"

# Exercise the actual launcher first (no model initialization for -version).
bash "$root/scripts/docker-sandbox.sh" run --image "$image" \
  --workspace "$test_dir/workspace" --offline -- -version

# Parameter tests cover the launcher argv. This separate image probe checks the
# kernel/runtime enforcement and bundled MCP server under those restrictions.
docker run --rm --init --name "$container" --cidfile "$test_dir/container.id" --pull never \
  --user "$uid:$gid" --read-only --network none \
  --cap-drop ALL --security-opt no-new-privileges=true \
  --memory 512m --memory-swap 512m --cpus 1 --pids-limit 64 \
  --workdir /workspace \
  --mount "type=bind,source=$test_dir/workspace,target=/workspace" \
  --tmpfs /tmp:rw,nosuid,nodev,size=64m,mode=1777 \
  --tmpfs "/home/claw:rw,nosuid,nodev,size=64m,mode=0700,uid=$uid,gid=$gid" \
  --env HOME=/home/claw --env "HOST_ONLY_PATH=$test_dir/host-only.txt" \
  --entrypoint /bin/bash "$image" -ceu '
    test "$(id -u)" != 0
    grep -Eq "^CapEff:[[:space:]]+0+$" /proc/self/status
    grep -Eq "^NoNewPrivs:[[:space:]]+1$" /proc/self/status
    grep -Eq "^[^ ]+ / [^ ]+ ro(,| )" /proc/mounts
    test ! -e /var/run/docker.sock
    test ! -e "$HOST_ONLY_PATH"
    if touch /usr/local/sandbox-root-probe 2>/dev/null; then
      printf "错误：容器根文件系统仍可写\n" >&2; exit 1
    fi
    printf "sandbox-ok\n" > /workspace/sandbox-proof.txt
    touch /tmp/temp-proof /home/claw/home-proof
    node - <<'"'"'NODE'"'"'
const os = require("os");
const { spawn } = require("child_process");
const external = Object.values(os.networkInterfaces()).flat().filter(x => !x.internal);
if (external.length) throw new Error("offline container has an external network interface");
// Test the preinstalled stdio server offline; never run npx or contact a model.
const child = spawn("mcp-server-filesystem", ["/workspace"], { stdio: ["pipe", "pipe", "inherit"] });
let buffer = "";
let complete = false;
const timer = setTimeout(() => {
  console.error("MCP smoke handshake timed out");
  child.kill();
  process.exitCode = 1;
}, 10000);
function send(message) { child.stdin.write(JSON.stringify(message) + "\n"); }
child.on("error", error => {
  clearTimeout(timer);
  console.error(error.message);
  process.exitCode = 1;
});
child.on("exit", () => {
  clearTimeout(timer);
  if (!complete) process.exitCode = 1;
});
child.stdout.on("data", chunk => {
  buffer += chunk.toString();
  let index;
  while ((index = buffer.indexOf("\n")) >= 0) {
    const line = buffer.slice(0, index);
    buffer = buffer.slice(index + 1);
    if (!line.trim()) continue;
    const response = JSON.parse(line);
    if (response.id === 1 && response.result) {
      send({ jsonrpc: "2.0", method: "notifications/initialized" });
      send({ jsonrpc: "2.0", id: 2, method: "tools/list", params: {} });
    } else if (response.id === 2 && response.result && response.result.tools.length > 0) {
      complete = true;
      console.log("MCP offline handshake/list: " + response.result.tools.length + " tools");
      clearTimeout(timer);
      child.stdin.end();
      child.kill();
    } else if (response.error) {
      console.error(JSON.stringify(response.error));
      child.kill();
      process.exitCode = 1;
    }
  }
});
send({ jsonrpc: "2.0", id: 1, method: "initialize", params: {
  protocolVersion: "2024-11-05", capabilities: {}, clientInfo: { name: "sandbox-smoke", version: "1" }
}});
NODE
  '
[[ $(< "$test_dir/workspace/sandbox-proof.txt") == sandbox-ok ]] || { printf '工作区写入验证失败\n' >&2; exit 1; }
if docker container inspect "$container" >/dev/null 2>&1; then
  printf '错误：容器退出后未清理\n' >&2
  exit 1
fi
printf 'Docker 沙盒冒烟测试通过（未调用模型）。\n'
