package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestIsShellCommand(t *testing.T) {
	tests := []struct {
		command string
		want    bool
	}{
		{command: "zsh", want: true},
		{command: "-bash", want: true},
		{command: "/bin/fish", want: true},
		{command: "remote-shell-mcp", want: false},
		{command: "node", want: false},
	}

	for _, test := range tests {
		if got := isShellCommand(test.command); got != test.want {
			t.Errorf("isShellCommand(%q) = %t, want %t", test.command, got, test.want)
		}
	}
}

func writeConfig(t *testing.T, content string) *Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tasks.yaml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	return cfg
}

// 准备隔离的 tmux 测试环境：临时 TMUX_TMPDIR + 独立 session 名，cleanup 时清理
func setupTestTmuxSession(t *testing.T) {
	t.Helper()

	tmuxDir, err := os.MkdirTemp("/tmp", "tt-")
	if err != nil {
		t.Fatalf("创建 tmux 临时目录: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(tmuxDir); err != nil {
			t.Errorf("删除 tmux 临时目录: %v", err)
		}
	})
	t.Setenv("TMUX_TMPDIR", tmuxDir)
	t.Setenv("TMUX", "")

	previousSession := SessionName
	SessionName = "tmux-tasks-test-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	t.Cleanup(func() {
		if exec.Command("tmux", "has-session", "-t", SessionName).Run() == nil {
			if output, err := exec.Command("tmux", "kill-session", "-t", SessionName).CombinedOutput(); err != nil {
				t.Errorf("结束测试 session: %v: %s", err, output)
			}
		}
		SessionName = previousSession
	})
}

func TestJumpInheritAndOverride(t *testing.T) {
	cfg := writeConfig(t, `
machine:
  ssh: prod
  jump: hk

tasks:
  inherit:
    command: echo inherit
  multi:
    ssh: other
    jump: [hk, hk2]
    command: echo multi
  direct:
    ssh: direct-host
    jump: []
    command: echo direct
  localTask:
    ssh: local
    command: echo local
`)

	tests := []struct {
		task     string
		wantSSH  string
		wantJump []string
	}{
		{task: "inherit", wantSSH: "prod", wantJump: []string{"hk"}},
		{task: "multi", wantSSH: "other", wantJump: []string{"hk", "hk2"}},
		{task: "direct", wantSSH: "direct-host", wantJump: nil},
		{task: "localTask", wantSSH: "", wantJump: nil},
	}

	for _, test := range tests {
		task, ok := cfg.GetTask(test.task)
		if !ok {
			t.Fatalf("task %s not found", test.task)
		}
		runner := NewRunnerForTask(cfg, task)
		if runner.SSH != test.wantSSH {
			t.Errorf("task %s ssh = %q, want %q", test.task, runner.SSH, test.wantSSH)
		}
		if !slices.Equal(runner.Jump, test.wantJump) {
			t.Errorf("task %s jump = %v, want %v", test.task, runner.Jump, test.wantJump)
		}
	}
}

func TestJumpHostsEmptyListIsNil(t *testing.T) {
	cfg := writeConfig(t, `
tasks:
  plain:
    ssh: host
    command: echo plain
`)

	task, _ := cfg.GetTask("plain")
	if task.Jump != nil {
		t.Errorf("未配置 jump 时不应被当成显式清空, got %v", task.Jump)
	}
}

func TestDescAlias(t *testing.T) {
	cfg := writeConfig(t, `
tasks:
  short:
    command: echo short
    desc: 简写描述
  long:
    command: echo long
    description: 完整描述
  both:
    command: echo both
    description: 完整优先
    desc: 不应生效
`)

	tests := []struct {
		task string
		want string
	}{
		{task: "short", want: "简写描述"},
		{task: "long", want: "完整描述"},
		{task: "both", want: "完整优先"},
	}

	for _, test := range tests {
		task, ok := cfg.GetTask(test.task)
		if !ok {
			t.Fatalf("task %s not found", test.task)
		}
		if task.Description != test.want {
			t.Errorf("task %s description = %q, want %q", test.task, task.Description, test.want)
		}
	}
}

// 缩短存活确认窗口，避免失败用例白等
func shortenConfirmTimeout(t *testing.T) {
	t.Helper()
	previousTimeout, previousInterval := startConfirmTimeout, startConfirmInterval
	startConfirmTimeout, startConfirmInterval = 400*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() {
		startConfirmTimeout, startConfirmInterval = previousTimeout, previousInterval
	})
}

// 依赖启动后进程立刻退出（如端口/bind 失败）要判失败，并跳过依赖它的任务
func TestDependencyFailureSkipsDependents(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux 未安装")
	}
	setupTestTmuxSession(t)
	shortenConfirmTimeout(t)

	cfg := writeConfig(t, `
tasks:
  db:
    command: sh -c 'exit 3'
    desc: 立刻退出的依赖
  app:
    command: sleep 60
    dependsOn: db
`)

	err := handleStart(cfg, nil)
	if err == nil {
		t.Fatal("依赖没启动成功时命令应失败")
	}
	if !strings.Contains(err.Error(), "db") {
		t.Errorf("错误信息 %q 未指出失败的任务 db", err.Error())
	}

	windows, err := (&Runner{}).ListWindows()
	if err != nil {
		t.Fatalf("查询窗口: %v", err)
	}
	if !slices.Equal(windows, []string{"db"}) {
		t.Errorf("窗口 = %v，期望依赖失败后不再启动 app", windows)
	}
}

// 没人依赖的任务不做存活确认：一次性命令（跑完就退）不应被判失败
func TestIndependentTaskSkipsAliveConfirm(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux 未安装")
	}
	setupTestTmuxSession(t)
	shortenConfirmTimeout(t)

	cfg := writeConfig(t, `
tasks:
  oneshot:
    command: sh -c 'exit 0'
    desc: 一次性任务
`)

	if err := handleStart(cfg, []string{"oneshot"}); err != nil {
		t.Fatalf("一次性任务不应被判失败: %v", err)
	}
}

// restart 时依赖没起来，依赖者同样跳过
func TestRestartSkipsDependentsWhenDependencyFails(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux 未安装")
	}
	setupTestTmuxSession(t)
	shortenConfirmTimeout(t)

	cfg := writeConfig(t, `
tasks:
  db:
    command: sh -c 'exit 3'
  app:
    command: sleep 60
    dependsOn: db
`)

	if err := handleRestart(cfg, []string{"app"}); err == nil {
		t.Fatal("依赖没启动成功时 restart 应失败")
	}

	windows, err := (&Runner{}).ListWindows()
	if err != nil {
		t.Fatalf("查询窗口: %v", err)
	}
	if !slices.Equal(windows, []string{"db"}) {
		t.Errorf("窗口 = %v，期望只留下失败的依赖窗口", windows)
	}
}

func TestDependsOnScalarAndList(t *testing.T) {
	cfg := writeConfig(t, `
tasks:
  db:
    command: sleep 60
  cache:
    command: sleep 60
  api:
    command: sleep 60
    dependsOn: db
  web:
    command: sleep 60
    dependsOn: [db, cache]
`)

	tests := []struct {
		task string
		want []string
	}{
		{task: "api", want: []string{"db"}},
		{task: "web", want: []string{"db", "cache"}},
		{task: "db", want: nil},
	}

	for _, test := range tests {
		task, ok := cfg.GetTask(test.task)
		if !ok {
			t.Fatalf("task %s not found", test.task)
		}
		if !slices.Equal([]string(task.DependsOn), test.want) {
			t.Errorf("task %s dependsOn = %v, want %v", test.task, task.DependsOn, test.want)
		}
	}
}

func TestDependsOnInvalidConfig(t *testing.T) {
	tests := map[string]struct {
		content string
		wantErr string
	}{
		"missing": {
			content: `
tasks:
  api:
    command: sleep 60
    dependsOn: db
`,
			wantErr: "不存在",
		},
		"self": {
			content: `
tasks:
  api:
    command: sleep 60
    dependsOn: api
`,
			wantErr: "自身",
		},
		"cycle": {
			content: `
tasks:
  a:
    command: sleep 60
    dependsOn: b
  b:
    command: sleep 60
    dependsOn: a
`,
			wantErr: "环",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "tasks.yaml")
			if err := os.WriteFile(path, []byte(test.content), 0o644); err != nil {
				t.Fatalf("write config: %v", err)
			}
			_, err := LoadConfig(path)
			if err == nil {
				t.Fatal("期望配置校验失败，实际通过")
			}
			if !strings.Contains(err.Error(), test.wantErr) {
				t.Errorf("错误信息 %q 不含 %q", err.Error(), test.wantErr)
			}
		})
	}
}

// 依赖层层分组：无依赖同层，被依赖的层必须先启动
func TestResolveDependencyLevels(t *testing.T) {
	cfg := writeConfig(t, `
tasks:
  net:
    command: sleep 60
  db:
    command: sleep 60
    dependsOn: net
  api:
    command: sleep 60
    dependsOn: db
  web:
    command: sleep 60
    dependsOn: db
  cache:
    command: sleep 60
`)

	names := func(levels [][]Task) [][]string {
		out := make([][]string, len(levels))
		for i, level := range levels {
			for _, task := range level {
				out[i] = append(out[i], task.Name)
			}
		}
		return out
	}

	tests := []struct {
		selected []string
		want     [][]string
	}{
		{selected: []string{"api"}, want: [][]string{{"net"}, {"db"}, {"api"}}},
		{selected: []string{"web", "cache"}, want: [][]string{{"net", "cache"}, {"db"}, {"web"}}},
		{selected: []string{"cache"}, want: [][]string{{"cache"}}},
	}

	for _, test := range tests {
		var selected []Task
		for _, name := range test.selected {
			task, ok := cfg.GetTask(name)
			if !ok {
				t.Fatalf("task %s not found", name)
			}
			selected = append(selected, task)
		}

		levels, err := resolveDependencyLevels(cfg, selected)
		if err != nil {
			t.Fatalf("解析依赖层级: %v", err)
		}
		if got := names(levels); !reflect.DeepEqual(got, test.want) {
			t.Errorf("选中 %v 的层级 = %v, want %v", test.selected, got, test.want)
		}
	}
}

// 被依赖的禁用任务不会因为别人依赖它而被拉起
func TestDisabledDependencySkipped(t *testing.T) {
	cfg := writeConfig(t, `
tasks:
  db:
    command: sleep 60
    disabled: true
  api:
    command: sleep 60
    dependsOn: db
`)

	task, _ := cfg.GetTask("api")
	levels, err := resolveDependencyLevels(cfg, []Task{task})
	if err != nil {
		t.Fatalf("解析依赖层级: %v", err)
	}
	if len(levels) != 1 || len(levels[0]) != 1 || levels[0][0].Name != "api" {
		t.Errorf("依赖层级 = %v，期望仅包含 api", levels)
	}
}

func TestDependsOnNullDuplicatesAndInvalidType(t *testing.T) {
	cfg := writeConfig(t, `
tasks:
  db:
    command: sleep 60
  cache:
    command: sleep 60
  empty:
    command: sleep 60
    dependsOn:
  tilde:
    command: sleep 60
    dependsOn: ~
  dedup:
    command: sleep 60
    dependsOn: [db, cache, db]
`)

	for _, name := range []string{"empty", "tilde"} {
		task, ok := cfg.GetTask(name)
		if !ok {
			t.Fatalf("task %s not found", name)
		}
		if len(task.DependsOn) != 0 {
			t.Errorf("%s dependsOn = %v, want empty", name, task.DependsOn)
		}
	}

	dedup, _ := cfg.GetTask("dedup")
	if !slices.Equal([]string(dedup.DependsOn), []string{"db", "cache"}) {
		t.Errorf("dedup dependsOn = %v, want [db cache]", dedup.DependsOn)
	}

	for _, invalid := range []string{
		"tasks:\n  a:\n    command: sleep 60\n    dependsOn: {x: y}\n",
		"tasks:\n  a:\n    command: sleep 60\n    dependsOn: [[x]]\n",
	} {
		path := filepath.Join(t.TempDir(), "tasks.yaml")
		if err := os.WriteFile(path, []byte(invalid), 0o644); err != nil {
			t.Fatalf("write config: %v", err)
		}
		if _, err := LoadConfig(path); err == nil {
			t.Errorf("非法 dependsOn 应报错: %s", invalid)
		}
	}
}

func TestDependsOnCycleIncludesPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasks.yaml")
	content := `
tasks:
  a:
    command: sleep 60
    dependsOn: b
  b:
    command: sleep 60
    dependsOn: c
  c:
    command: sleep 60
    dependsOn: a
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	_, err := LoadConfig(path)
	if err == nil {
		t.Fatal("期望环检测报错")
	}
	if !strings.Contains(err.Error(), "a -> b -> c -> a") {
		t.Errorf("错误信息 %q 未包含完整环路径", err.Error())
	}
}

func TestDependedTasksIgnoresDisabled(t *testing.T) {
	cfg := writeConfig(t, `
tasks:
  oneshot:
    command: echo ok
  legacy:
    command: sleep 60
    disabled: true
    dependsOn: oneshot
`)

	depended := cfg.dependedTasks()
	if depended["oneshot"] {
		t.Errorf("禁用任务的依赖不应将 oneshot 标记为被依赖")
	}
}

func TestRunLevelsDiamondAndFailurePropagation(t *testing.T) {
	cfg := writeConfig(t, `
tasks:
  a:
    command: sleep 60
  b:
    command: sleep 60
    dependsOn: a
  c:
    command: sleep 60
    dependsOn: a
  d:
    command: sleep 60
    dependsOn: [b, c]
  e:
    command: sleep 60
`)

	levels, err := resolveDependencyLevels(cfg, cfg.Tasks)
	if err != nil {
		t.Fatalf("resolveDependencyLevels: %v", err)
	}

	var mu sync.Mutex
	var executed []string
	err = runLevels(levels, 10, func(task Task) taskOutcome {
		mu.Lock()
		executed = append(executed, task.Name)
		mu.Unlock()
		if task.Name == "b" {
			return taskOutcome{msg: "b failed\n", ok: false}
		}
		return taskOutcome{msg: task.Name + " ok\n", ok: true}
	})

	if err == nil {
		t.Fatal("期望返回失败汇总错误")
	}
	if !strings.Contains(err.Error(), "1 个任务未能启动: b") {
		t.Errorf("错误信息 = %q，期望仅包含失败的任务 b（不含被跳过的 d）", err.Error())
	}
	if slices.Contains(executed, "d") {
		t.Errorf("下游 d 在上游 b 失败后仍被执行: %v", executed)
	}
}

// start 单个任务时先启动它声明的依赖，窗口按依赖顺序创建
func TestStartDependenciesFirst(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux 未安装")
	}
	setupTestTmuxSession(t)

	cfg := writeConfig(t, `
tasks:
  net:
    command: sleep 60
  app:
    command: sleep 60
    dependsOn: net
`)

	if err := handleStart(cfg, []string{"app"}); err != nil {
		t.Fatalf("启动任务: %v", err)
	}

	windows, err := (&Runner{}).ListWindows()
	if err != nil {
		t.Fatalf("查询窗口: %v", err)
	}
	if !slices.Equal(windows, []string{"net", "app"}) {
		t.Errorf("窗口 = %v，期望依赖先于 app 创建", windows)
	}
}

// restart 只重启被点名的任务，已在运行的依赖复用不动
func TestRestartKeepsRunningDependency(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux 未安装")
	}
	setupTestTmuxSession(t)

	cfg := writeConfig(t, `
tasks:
  net:
    command: sleep 60
  app:
    command: sleep 60
    dependsOn: net
`)

	if err := handleStart(cfg, []string{"app"}); err != nil {
		t.Fatalf("启动任务: %v", err)
	}

	netTask, _ := cfg.GetTask("net")
	netRunner := NewRunnerForTask(cfg, netTask)
	netPid := findChildPid(waitTaskRunning(t, netRunner, "net").PID, "sleep")

	appTask, _ := cfg.GetTask("app")
	appRunner := NewRunnerForTask(cfg, appTask)
	appPid := findChildPid(waitTaskRunning(t, appRunner, "app").PID, "sleep")

	if err := handleRestart(cfg, []string{"app"}); err != nil {
		t.Fatalf("重启任务: %v", err)
	}

	if pid := findChildPid(waitTaskRunning(t, netRunner, "net").PID, "sleep"); pid != netPid {
		t.Errorf("依赖 net 被无谓重启：%d -> %d", netPid, pid)
	}
	if pid := findChildPid(waitTaskRunning(t, appRunner, "app").PID, "sleep"); pid == appPid {
		t.Errorf("app 未被重启，进程仍是 %d", appPid)
	}
}

// restart 时依赖没在运行就先按顺序拉起
func TestRestartStartsMissingDependency(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux 未安装")
	}
	setupTestTmuxSession(t)

	cfg := writeConfig(t, `
tasks:
  net:
    command: sleep 60
  app:
    command: sleep 60
    dependsOn: net
`)

	if err := handleRestart(cfg, []string{"app"}); err != nil {
		t.Fatalf("重启任务: %v", err)
	}

	windows, err := (&Runner{}).ListWindows()
	if err != nil {
		t.Fatalf("查询窗口: %v", err)
	}
	if !slices.Equal(windows, []string{"net", "app"}) {
		t.Errorf("窗口 = %v，期望依赖先被拉起", windows)
	}
}

func TestSSHArgsWithJump(t *testing.T) {
	runner := &Runner{SSH: "prod", Jump: JumpHosts{"hk", "hk2"}}

	args := runner.sshArgs(false)
	if !containsPair(args, "-J", "hk,hk2") {
		t.Errorf("sshArgs 缺少 -J hk,hk2: %v", args)
	}
	if !slices.Contains(args, "-A") {
		t.Errorf("经中转时应转发 agent: %v", args)
	}
	if !containsPair(args, "-o", "BatchMode=yes") {
		t.Errorf("非交互模式应带 BatchMode: %v", args)
	}
	if containsPair(args, "-o", "ControlMaster=auto") || slices.ContainsFunc(args, func(arg string) bool {
		return strings.HasPrefix(arg, "ControlPath=")
	}) {
		t.Errorf("应跟随 ~/.ssh/config，不覆盖连接复用: %v", args)
	}

	interactive := runner.sshArgs(true)
	if containsPair(interactive, "-o", "BatchMode=yes") {
		t.Errorf("交互模式不应带 BatchMode: %v", interactive)
	}

	local := &Runner{SSH: "prod"}
	if slices.Contains(local.sshArgs(false), "-A") {
		t.Errorf("直连不应转发 agent: %v", local.sshArgs(false))
	}
}

func TestDestIsolatesJumpChain(t *testing.T) {
	direct := &Runner{SSH: "prod"}
	viaHK := &Runner{SSH: "prod", Jump: JumpHosts{"hk"}}
	viaJP := &Runner{SSH: "prod", Jump: JumpHosts{"jp"}}

	if direct.Dest() == viaHK.Dest() {
		t.Errorf("直连与中转目标应区分: %q", direct.Dest())
	}
	if viaHK.Dest() == viaJP.Dest() {
		t.Errorf("不同中转链应区分: %q", viaHK.Dest())
	}
}

func TestSummarizeErr(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "多行 ssh 错误取首个有效行",
			err:  errors.New("Warning: Permanently added 'jp' to the list\n\nConnection timed out during banner exchange\nConnection to UNKNOWN port 65535 timed out: exit status 255"),
			want: "Connection timed out during banner exchange",
		},
		{
			name: "空错误",
			err:  errors.New("  \n"),
			want: "未知错误",
		},
	}

	for _, test := range tests {
		if got := summarizeErr(test.err); got != test.want {
			t.Errorf("%s: summarizeErr() = %q, want %q", test.name, got, test.want)
		}
	}
}

func containsPair(args []string, key, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == key && args[i+1] == value {
			return true
		}
	}
	return false
}

func TestStopMissingTasksBeforeStartRestart(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux 未安装")
	}

	for _, command := range []string{"start", "restart"} {
		t.Run(command, func(t *testing.T) {
			setupTestTmuxSession(t)

			cfg := writeConfig(t, `
tasks:
  keep:
    command: sleep 60
`)
			if output, err := exec.Command("tmux", "new-session", "-d", "-s", SessionName, "-n", "keep").CombinedOutput(); err != nil {
				t.Fatalf("创建测试 session: %v: %s", err, output)
			}
			if output, err := exec.Command("tmux", "new-window", "-t", SessionName, "-n", "orphan").CombinedOutput(); err != nil {
				t.Fatalf("创建遗留窗口: %v: %s", err, output)
			}

			var err error
			switch command {
			case "start":
				err = handleStart(cfg, []string{"keep"})
			case "restart":
				err = handleRestart(cfg, []string{"keep"})
			}
			if err != nil {
				t.Fatalf("%s 失败: %v", command, err)
			}

			windows, err := (&Runner{}).ListWindows()
			if err != nil {
				t.Fatalf("查询窗口: %v", err)
			}
			if !slices.Equal(windows, []string{"keep"}) {
				t.Errorf("窗口 = %v，期望仅保留 keep", windows)
			}
		})
	}
}

func TestStartStopsWindowsWhenConfigHasNoTasks(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux 未安装")
	}

	setupTestTmuxSession(t)

	if output, err := exec.Command("tmux", "new-session", "-d", "-s", SessionName, "-n", "orphan").CombinedOutput(); err != nil {
		t.Fatalf("创建遗留窗口: %v: %s", err, output)
	}
	if err := handleStart(writeConfig(t, "tasks: {}\n"), nil); err != nil {
		t.Fatalf("start 失败: %v", err)
	}
	windows, err := (&Runner{}).ListWindows()
	if err != nil {
		t.Fatalf("查询窗口: %v", err)
	}
	if len(windows) != 0 {
		t.Errorf("仍有遗留窗口: %v", windows)
	}
}

func TestReadyCheckWaitsAndBlocksDownstreamOnTimeout(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux 未安装")
	}
	setupTestTmuxSession(t)

	oldTimeout, oldInterval := readyCheckTimeout, readyCheckInterval
	readyCheckTimeout = 600 * time.Millisecond
	readyCheckInterval = 100 * time.Millisecond
	t.Cleanup(func() {
		readyCheckTimeout = oldTimeout
		readyCheckInterval = oldInterval
	})

	flagFile := filepath.Join(t.TempDir(), "ready.flag")
	cfg := writeConfig(t, `
tasks:
  svc:
    command: sleep 0.2 && touch `+flagFile+` && sleep 60
    readyCheck: test -f `+flagFile+`
  consumer:
    command: sleep 60
    dependsOn: svc
`)
	if err := handleStart(cfg, nil); err != nil {
		t.Fatalf("期望 readyCheck 成功后启动下游，却失败: %v", err)
	}
	if _, err := os.Stat(flagFile); err != nil {
		t.Fatalf("下游启动前 flagFile 应已存在: %v", err)
	}

	// readyCheck 始终失败时应阻断下游
	setupTestTmuxSession(t)
	cfgFail := writeConfig(t, `
tasks:
  svc:
    command: sleep 60
    readyCheck: "false"
  consumer:
    command: sleep 60
    dependsOn: svc
`)
	if err := handleStart(cfgFail, nil); err == nil {
		t.Fatal("readyCheck 超时应返回错误")
	}
	windows, err := (&Runner{}).ListWindows()
	if err != nil {
		t.Fatalf("查询窗口: %v", err)
	}
	if slices.Contains(windows, "consumer") {
		t.Errorf("上游 readyCheck 未通过时不应启动下游 consumer: %v", windows)
	}
}

// 按父进程查找指定命令名的子进程 pid
func findChildPid(parentPid int, comm string) int {
	output, err := exec.Command("ps", "-eo", "pid=,ppid=,comm=").Output()
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		ppid, err := strconv.Atoi(fields[1])
		if err != nil || ppid != parentPid {
			continue
		}
		if filepath.Base(fields[2]) != comm {
			continue
		}
		if pid, err := strconv.Atoi(fields[0]); err == nil {
			return pid
		}
	}
	return 0
}

func isProcessAlive(pid int) bool {
	output, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return false
	}
	stat := strings.TrimSpace(string(output))
	return stat != "" && !strings.HasPrefix(stat, "Z")
}

// waitTaskRunning 等到任务被判为运行中（命令进程已接管 pane）
func waitTaskRunning(t *testing.T, runner *Runner, name string) *TaskStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		status, err := runner.GetTaskStatus(name)
		if err == nil && status.Running {
			return status
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("任务 %s 未进入运行状态", name)
	return nil
}

// 停任务时 kill-window 只发 SIGHUP，忽略 SIGHUP 的程序必须被补刀，否则会漏成孤儿占端口
func TestStopTaskKillsChildIgnoringHup(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux 未安装")
	}
	setupTestTmuxSession(t)

	runner := &Runner{}
	// 子进程继承被忽略的 SIGHUP，模拟把 SIGHUP 当"重载配置"的守护进程
	task := Task{Name: "stubborn", Command: `sh -c 'trap "" HUP; exec sleep 60'`}
	if err := runner.StartTask(task); err != nil {
		t.Fatalf("启动任务: %v", err)
	}

	sleepPid := findChildPid(waitTaskRunning(t, runner, "stubborn").PID, "sleep")
	if sleepPid == 0 {
		t.Fatal("任务进程未启动")
	}

	if err := runner.StopTask("stubborn"); err != nil {
		t.Fatalf("停止任务: %v", err)
	}

	if isProcessAlive(sleepPid) {
		_ = exec.Command("kill", "-9", strconv.Itoa(sleepPid)).Run()
		t.Errorf("停止任务后进程 %d 仍存活", sleepPid)
	}
}

// 禁用任务不应被 restart 顺手拉起：未运行则忽略，运行中则正常重启
func TestRestartDisabledTaskOnlyWhenRunning(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux 未安装")
	}
	setupTestTmuxSession(t)

	cfg := writeConfig(t, `
tasks:
  idle:
    command: sleep 60
    disabled: true
  active:
    command: sleep 60
    disabled: true
`)

	if err := handleRestart(cfg, []string{"idle"}); err != nil {
		t.Fatalf("重启未运行的禁用任务: %v", err)
	}
	if windows, err := (&Runner{}).ListWindows(); err != nil {
		t.Fatalf("查询窗口: %v", err)
	} else if len(windows) != 0 {
		t.Fatalf("未运行的禁用任务被拉起: %v", windows)
	}

	task, ok := cfg.GetTask("active")
	if !ok {
		t.Fatal("任务 active 不存在")
	}
	runner := NewRunnerForTask(cfg, task)
	if err := runner.StartTask(task); err != nil {
		t.Fatalf("启动任务: %v", err)
	}
	oldPid := findChildPid(waitTaskRunning(t, runner, "active").PID, "sleep")
	if oldPid == 0 {
		t.Fatal("任务进程未启动")
	}

	if err := handleRestart(cfg, []string{"active"}); err != nil {
		t.Fatalf("重启运行中的禁用任务: %v", err)
	}
	newPid := findChildPid(waitTaskRunning(t, runner, "active").PID, "sleep")
	if newPid == 0 {
		t.Fatal("重启后任务进程未启动")
	}
	if newPid == oldPid {
		t.Errorf("运行中的禁用任务未被重启，进程仍是 %d", oldPid)
	}
}
