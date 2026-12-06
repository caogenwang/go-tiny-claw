package scripts

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Re-exec the test binary as docker/id. No daemon, image or model is used.
func TestMain(m *testing.M) {
	if os.Getenv("CLAW_SANDBOX_FAKE_COMMAND") == "1" {
		if filepath.Base(os.Args[0]) == "id" {
			value := "1001"
			if len(os.Args) > 1 && os.Args[1] == "-g" {
				value = "1001"
			} else if os.Getenv("FAKE_ROOT") == "1" {
				value = "0"
			}
			fmt.Println(value)
			os.Exit(0)
		}
		f, err := os.OpenFile(os.Getenv("FAKE_DOCKER_LOG"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			os.Exit(3)
		}
		_ = json.NewEncoder(f).Encode(os.Args[1:])
		_ = f.Close()
		if len(os.Args) > 1 && os.Args[1] == os.Getenv("FAKE_DOCKER_FAIL") {
			fmt.Fprintln(os.Stderr, "fake Docker diagnostic: "+os.Args[1]+" failed")
			os.Exit(1)
		}
		if len(os.Args) > 2 && os.Args[1] == "context" && os.Args[2] == "show" {
			fmt.Println("sandbox-test-context")
		}
		if len(os.Args) > 2 && os.Args[1] == "image" && os.Args[2] == "inspect" {
			ref := os.Args[len(os.Args)-1]
			if ref == os.Getenv("FAKE_DOCKER_FAIL_TAG") {
				message := os.Getenv("FAKE_DOCKER_TAG_ERROR")
				if message == "" {
					message = "Error response from daemon: No such image: " + ref
				}
				fmt.Fprintln(os.Stderr, message)
				os.Exit(1)
			}
			if ref == os.Getenv("FAKE_DOCKER_FAIL_ID") {
				fmt.Fprintln(os.Stderr, "Error response from daemon: No such image: "+ref)
				os.Exit(1)
			}
		}
		if len(os.Args) > 2 && os.Args[1] == "image" && os.Args[2] == "ls" {
			fmt.Print(os.Getenv("FAKE_DOCKER_IMAGE_ROWS"))
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runSandbox(t *testing.T, env []string, args ...string) (string, [][]string, error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Docker launcher requires bash on a Unix host")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	for _, name := range []string{"docker", "id"} {
		if err := os.Symlink(exe, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	log := filepath.Join(bin, "calls.jsonl")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", append([]string{"docker-sandbox.sh"}, args...)...)
	cmd.Env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"CLAW_SANDBOX_FAKE_COMMAND=1", "FAKE_DOCKER_LOG="+log,
		"CLAW_BASE_URL=", "CLAW_MODEL=", "CLAW_API_KEY=", "ZHIPU_API_KEY=",
		"FAKE_DOCKER_FAIL=", "FAKE_ROOT=", "FAKE_DOCKER_FAIL_TAG=",
		"FAKE_DOCKER_TAG_ERROR=", "FAKE_DOCKER_FAIL_ID=", "FAKE_DOCKER_IMAGE_ROWS=")
	cmd.Env = append(cmd.Env, env...)
	output, runErr := cmd.CombinedOutput()
	var calls [][]string
	data, err := os.ReadFile(log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var call []string
		if err := json.Unmarshal([]byte(line), &call); err != nil {
			t.Fatal(err)
		}
		calls = append(calls, call)
	}
	return string(output), calls, runErr
}

func hasPair(args []string, flag, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

func TestSandboxRunSafetyAndArguments(t *testing.T) {
	workspace := filepath.Join(t.TempDir(), "含空格 workspace")
	if err := os.Mkdir(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	output, calls, err := runSandbox(t, []string{
		"CLAW_API_KEY=synthetic-test-key", "CLAW_MODEL=test-model", "UNRELATED_SECRET=synthetic-other-key",
	}, "run", "--workspace", workspace, "--", "-plan=false", "-prompt", "列出文件；不要拆分参数")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, output)
	}
	if len(calls) != 3 {
		t.Fatalf("expected info, image inspect, run: %v", calls)
	}
	args := calls[2]
	for flag, value := range map[string]string{
		"--user": "1001:1001", "--cap-drop": "ALL", "--security-opt": "no-new-privileges=true",
		"--memory": "1g", "--memory-swap": "1g", "--cpus": "2", "--pids-limit": "128",
		"--workdir": "/workspace", "--network": "bridge", "--pull": "never",
		"--add-host": "host.docker.internal:host-gateway", "-dir": "/workspace",
		"--mount": "type=bind,source=" + workspace + ",target=/workspace",
		"-prompt": "列出文件；不要拆分参数",
	} {
		// Resolve /var -> /private/var on macOS, just as the script does.
		if flag == "--mount" {
			real, err := filepath.EvalSymlinks(workspace)
			if err != nil {
				t.Fatal(err)
			}
			value = "type=bind,source=" + real + ",target=/workspace"
		}
		if !hasPair(args, flag, value) {
			t.Errorf("missing %s %q: %v", flag, value, args)
		}
	}
	joined := " " + strings.Join(args, " ") + " "
	for _, flag := range []string{" --rm ", " --init ", " --read-only ", " --interactive "} {
		if !strings.Contains(joined, flag) {
			t.Errorf("missing %s", flag)
		}
	}
	if !hasPair(args, "--env", "CLAW_API_KEY") || !hasPair(args, "--env", "CLAW_MODEL") {
		t.Fatalf("model env not forwarded by name: %v", args)
	}
	for _, forbidden := range []string{"synthetic-test-key", "synthetic-other-key", "UNRELATED_SECRET", "docker.sock", "--privileged", "--env-file"} {
		if strings.Contains(joined+output, forbidden) {
			t.Errorf("unexpected secret or unsafe argument: %s", forbidden)
		}
	}
}

func TestSandboxDryRunOffline(t *testing.T) {
	output, calls, err := runSandbox(t, []string{"CLAW_API_KEY=synthetic-test-key"},
		"run", "--workspace", t.TempDir(), "--offline", "--dry-run", "--", "-version")
	if err != nil {
		t.Fatalf("dry-run: %v\n%s", err, output)
	}
	if len(calls) != 0 || !strings.Contains(output, "--network none") || strings.Contains(output, "--add-host") {
		t.Fatalf("dry-run must not contact Docker; offline must not add host mapping: %v\n%s", calls, output)
	}
	if strings.Contains(output, "synthetic-test-key") {
		t.Fatal("dry-run leaked credential value")
	}
}

func TestSandboxRejectsUnsafeOrInvalidArguments(t *testing.T) {
	workspace := t.TempDir()
	cases := [][]string{
		{"run", "--", "-version"},
		{"run", "--workspace", "/", "--", "-version"},
		{"run", "--workspace", filepath.Join(workspace, "missing"), "--", "-version"},
		{"run", "--workspace", workspace, "-prompt", "missing separator"},
		{"run", "--workspace", workspace, "--", "-dir=/etc"},
		{"run", "--workspace", workspace, "--", "--dir", "/etc"},
		{"run", "--workspace", workspace, "--pids-limit", "-1", "--", "-version"},
		{"run", "--workspace", workspace, "--cpus", "0.0", "--", "-version"},
		{"run", "--workspace", workspace, "--memory", "0", "--", "-version"},
		{"run", "--workspace", workspace, "--privileged", "--", "-version"},
		{"build", "--version", "bad version"},
		{"build", "--offline"},
	}
	for _, args := range cases {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			output, calls, err := runSandbox(t, nil, args...)
			if err == nil || len(calls) != 0 {
				t.Fatalf("must reject before Docker: %v, %v\n%s", err, calls, output)
			}
		})
	}
}

func TestSandboxRejectsHomeAndCommaMount(t *testing.T) {
	workspace := t.TempDir()
	_, calls, err := runSandbox(t, []string{"HOME=" + workspace}, "run", "--workspace", workspace, "--", "-version")
	if err == nil || len(calls) != 0 {
		t.Fatalf("host HOME must not be mounted: %v, %v", err, calls)
	}
	withComma := filepath.Join(workspace, "comma,path")
	if err := os.Mkdir(withComma, 0o700); err != nil {
		t.Fatal(err)
	}
	_, calls, err = runSandbox(t, nil, "run", "--workspace", withComma, "--", "-version")
	if err == nil || len(calls) != 0 {
		t.Fatalf("ambiguous mount must be rejected: %v, %v", err, calls)
	}
}

func TestSandboxResourceOverrides(t *testing.T) {
	output, calls, err := runSandbox(t, nil, "run", "--workspace", t.TempDir(),
		"--memory", "512m", "--cpus", "0.5", "--pids-limit", "64", "--offline", "--", "-version")
	if err != nil || len(calls) != 3 {
		t.Fatalf("resource overrides: %v, %v\n%s", err, calls, output)
	}
	for flag, value := range map[string]string{"--memory": "512m", "--memory-swap": "512m", "--cpus": "0.5", "--pids-limit": "64", "--network": "none"} {
		if !hasPair(calls[2], flag, value) {
			t.Errorf("missing resource override %s %s", flag, value)
		}
	}
}

func TestSandboxRejectsRoot(t *testing.T) {
	_, calls, err := runSandbox(t, []string{"FAKE_ROOT=1"}, "run", "--workspace", t.TempDir(), "--", "-version")
	if err == nil || len(calls) != 0 {
		t.Fatalf("root must be rejected before Docker: %v, %v", err, calls)
	}
}

func TestSandboxImageInspectFailureMessage(t *testing.T) {
	output, calls, err := runSandbox(t, []string{"FAKE_DOCKER_FAIL=image"},
		"run", "--workspace", t.TempDir(), "--image", "claw:test", "--", "-version")
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 2 {
		t.Fatalf("expected a controlled error (exit 2), got %v\n%s", err, output)
	}
	if len(calls) != 3 || strings.Join(calls[2], " ") != "context show" {
		t.Fatalf("must show context after inspect fails, without starting a container: %v", calls)
	}
	for _, want := range []string{"本地镜像检查失败：claw:test；", "fake Docker diagnostic: image failed", "Docker 命令路径：", "Docker context：sandbox-test-context"} {
		if !strings.Contains(output, want) {
			t.Errorf("missing diagnostic %q: %s", want, output)
		}
	}
	if strings.Contains(output, "unbound variable") {
		t.Fatalf("image name next to Chinese punctuation must be expanded correctly: %s", output)
	}
}

func TestSandboxDockerFailuresDoNotFallBack(t *testing.T) {
	for _, stage := range []string{"info", "image", "run"} {
		t.Run(stage, func(t *testing.T) {
			_, calls, err := runSandbox(t, []string{"FAKE_DOCKER_FAIL=" + stage},
				"run", "--workspace", t.TempDir(), "--", "-version")
			if err == nil {
				t.Fatalf("Docker failure must propagate: %v", calls)
			}
		})
	}
}

func TestSandboxFallsBackToVerifiedExactImageID(t *testing.T) {
	id := "sha256:" + strings.Repeat("a", 64)
	for _, mode := range []string{"run", "web"} {
		t.Run(mode, func(t *testing.T) {
			output, calls, err := runSandbox(t, []string{
				"FAKE_DOCKER_FAIL_TAG=claw:test", "FAKE_DOCKER_IMAGE_ROWS=claw:test " + id + "\n",
			}, mode, "--workspace", t.TempDir(), "--image", "claw:test", "--", "-session", "id-fallback")
			if err != nil || len(calls) != 5 {
				t.Fatalf("verified ID fallback: %v, %v\n%s", err, calls, output)
			}
			if !hasPair(calls[2], "--filter", "reference=claw:test") || calls[3][len(calls[3])-1] != id {
				t.Fatalf("must exact-match the tag and inspect its ID: %v", calls)
			}
			if !hasPair(calls[4], id, "-dir") || hasPair(calls[4], "claw:test", "-dir") {
				t.Fatalf("docker run must actually use the verified ID: %v", calls[4])
			}
			for flag, value := range map[string]string{
				"--cap-drop": "ALL", "--security-opt": "no-new-privileges=true", "-dir": "/workspace",
			} {
				if !hasPair(calls[4], flag, value) {
					t.Errorf("fallback dropped safety option %s %s", flag, value)
				}
			}
		})
	}
}

func TestSandboxRejectsUnsafeImageIDFallback(t *testing.T) {
	id := "sha256:" + strings.Repeat("a", 64)
	otherID := "sha256:" + strings.Repeat("b", 64)
	cases := []struct {
		name string
		env  []string
	}{
		{"missing", nil},
		{"different-tag", []string{"FAKE_DOCKER_IMAGE_ROWS=claw:test-other " + id + "\n"}},
		{"ambiguous", []string{"FAKE_DOCKER_IMAGE_ROWS=claw:test " + id + "\nclaw:test " + otherID + "\n"}},
		{"invalid-id", []string{"FAKE_DOCKER_IMAGE_ROWS=claw:test not-an-image-id\n"}},
		{"unverified-id", []string{"FAKE_DOCKER_IMAGE_ROWS=claw:test " + id + "\n", "FAKE_DOCKER_FAIL_ID=" + id}},
		{"permission-denied", []string{"FAKE_DOCKER_TAG_ERROR=permission denied", "FAKE_DOCKER_IMAGE_ROWS=claw:test " + id + "\n"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := append([]string{"FAKE_DOCKER_FAIL_TAG=claw:test"}, tc.env...)
			output, calls, err := runSandbox(t, env, "run", "--workspace", t.TempDir(), "--image", "claw:test", "--", "-version")
			if err == nil {
				t.Fatalf("must reject unsafe fallback: %v\n%s", calls, output)
			}
			for _, call := range calls {
				if len(call) > 0 && call[0] == "run" {
					t.Fatalf("started an unverified image: %v", calls)
				}
				if tc.name == "permission-denied" && len(call) > 1 && call[0] == "image" && call[1] == "ls" {
					t.Fatalf("must not fall back on a permission error: %v", calls)
				}
			}
		})
	}
}

func TestSandboxWebLoopbackAndEntrypoint(t *testing.T) {
	output, calls, err := runSandbox(t, nil, "web", "--workspace", t.TempDir(),
		"--port", "8788", "--name", "claw-web-test", "--", "-session", "docker_web_test")
	if err != nil || len(calls) != 3 {
		t.Fatalf("web: %v, %v\n%s", err, calls, output)
	}
	args := calls[2]
	for flag, value := range map[string]string{
		"--publish": "127.0.0.1:8788:8787", "--name": "claw-web-test",
		"--entrypoint": "/usr/local/bin/claw-web", "-addr": "0.0.0.0:8787",
		"--security-opt": "no-new-privileges=true", "--network": "bridge",
		"-dir": "/workspace", "-session": "docker_web_test",
	} {
		if !hasPair(args, flag, value) {
			t.Errorf("missing web option %s %s", flag, value)
		}
	}
	joined := " " + strings.Join(args, " ") + " "
	if !strings.Contains(joined, " --detach ") || strings.Contains(joined, " --interactive ") || strings.Contains(joined, " --tty ") {
		t.Fatalf("web must be detached without a terminal: %v", args)
	}
}

func TestSandboxWebRejectsUnsafeOverrides(t *testing.T) {
	workspace := t.TempDir()
	for _, args := range [][]string{
		{"web", "--workspace", workspace, "--port", "0", "--"},
		{"web", "--workspace", workspace, "--port", "65536", "--"},
		{"web", "--workspace", workspace, "--port", "0.0.0.0:8787", "--"},
		{"web", "--workspace", workspace, "--name", "invalid/name", "--"},
		{"web", "--workspace", workspace, "--offline", "--"},
		{"web", "--workspace", workspace, "--", "-addr=127.0.0.1:9999"},
		{"run", "--workspace", workspace, "--port", "8787", "--", "-version"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			output, calls, err := runSandbox(t, nil, args...)
			if err == nil || len(calls) != 0 {
				t.Fatalf("unsafe web argument accepted: %v, %v\n%s", err, calls, output)
			}
		})
	}
}

func TestSandboxBuild(t *testing.T) {
	output, calls, err := runSandbox(t, nil, "build", "--image", "claw:test", "--version", "v0.1.0")
	if err != nil || len(calls) != 2 {
		t.Fatalf("build: %v, %v\n%s", err, calls, output)
	}
	if !hasPair(calls[1], "--tag", "claw:test") || !hasPair(calls[1], "--build-arg", "VERSION=v0.1.0") {
		t.Fatalf("wrong build arguments: %v", calls)
	}
}
