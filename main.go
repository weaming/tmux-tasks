package main

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mattn/go-runewidth"
)

// STATUS_WIDTH 状态列的视觉宽度
const STATUS_WIDTH = 10

// 启动后确认进程存活的轮询间隔与超时上限（被依赖的任务才做确认）
var (
	startConfirmInterval = 120 * time.Millisecond
	startConfirmTimeout  = 8 * time.Second
	readyCheckInterval   = 250 * time.Millisecond
	readyCheckTimeout    = 10 * time.Second
)

func main() {
	if err := run(os.Args); err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) < 2 || args[1] == "-h" || args[1] == "--help" {
		return usage()
	}

	configPath := GetConfigPath()
	cfg, err := LoadConfig(configPath)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	command := args[1]

	switch command {
	case "list":
		return listTasks(cfg)
	case "start":
		return handleStart(cfg, args[2:])
	case "stop":
		return handleStop(cfg, args[2:])
	case "restart":
		return handleRestart(cfg, args[2:])
	case "status":
		return handleStatus(cfg, args[2:])
	case "logs":
		return handleLogs(cfg, args[2:])
	default:
		return usage()
	}
}

func usage() error {
	fmt.Println("Usage: tmux-tasks <command> [task names...]")
	fmt.Println()
	fmt.Println("Environments:")
	fmt.Printf("  TMUX_SESSION_NAME  tmux session name (current: %s)\n", SessionName)
	fmt.Printf("  TMUX_TASKS         config file path (current: %s)\n", GetConfigPath())
	fmt.Println()
	fmt.Println("Commands:")
	fmt.Println("  list                list all tasks with status")
	fmt.Println("  start [names...]    start tasks (all if no args, supports wildcards)")
	fmt.Println("  stop [names...]     stop tasks (all if no args, supports wildcards)")
	fmt.Println("  restart [names...]  restart tasks (all if no args, supports wildcards)")
	fmt.Println("  status [names...]   show task status detail")
	fmt.Println("  logs [-f] [names..] view task logs (-f to follow)")
	fmt.Println()
	fmt.Println("Config fields (per task):")
	fmt.Println("  command      shell command to run")
	fmt.Println("  cwd          working directory")
	fmt.Println("  env          environment variables (map)")
	fmt.Println("  disabled     exclude from all/wildcard operations (bool); restart")
	fmt.Println("               only restarts it when it is running")
	fmt.Println("  ssh          run on remote host via SSH (host or 'local')")
	fmt.Println("  jump         jump hosts for SSH (hk or [hk, hk2]; [] disables)")
	fmt.Println("  dependsOn    tasks started before this one (name or [a, b])")
	fmt.Println("  readyCheck   shell command returning 0 when task is ready")
	fmt.Println("  description  task description (alias: desc)")
	fmt.Println()
	fmt.Println("start/restart 先按依赖顺序启动（并补齐未运行的依赖），同层并发；")
	fmt.Println("依赖启动失败时下游记 SKIP 且命令返回非 0")
	fmt.Println()
	fmt.Println("Config top-level fields:")
	fmt.Println("  machine.ssh  default SSH host for all tasks")
	fmt.Println("  machine.jump default jump hosts (bastion) for all tasks")
	fmt.Println("  inheritPath  inherit host PATH into task env (default: false,")
	fmt.Println("               auto-enabled inside Docker containers)")
	return nil
}

// 计算名称列的格式化宽度
func calcNameWidth(cfg *Config) int {
	minNameWidth := runewidth.StringWidth("名称")
	for _, task := range cfg.Tasks {
		width := runewidth.StringWidth(task.Name) + 2
		if width > minNameWidth {
			minNameWidth = width
		}
	}
	return minNameWidth
}

// 按视觉宽度填充字符串
func padVisual(s string, width int) string {
	return runewidth.FillRight(s, width)
}

// printTaskHeader 打印任务表头
func printTaskHeader(nameWidth int) {
	fmt.Printf("\x1b[1m%s %s %s\x1b[0m\n", padVisual("名称", nameWidth), padVisual("状态", STATUS_WIDTH), "描述")
}

// taskRow 渲染一行任务结果：名称、状态、任务描述
func taskRow(task Task, status, ansiColor string, nameWidth int) string {
	return taskRowWithDesc(task, status, ansiColor, task.Description, nameWidth)
}

// taskRowWithDesc 渲染一行任务结果，描述可覆盖（用于说明失败、跳过的原因）
func taskRowWithDesc(task Task, status, ansiColor, desc string, nameWidth int) string {
	if desc == "" {
		desc = "-"
	}
	return fmt.Sprintf("%s %s %s\n", padVisual(task.Name, nameWidth), colorPaddedStatus(status, ansiColor, STATUS_WIDTH), desc)
}

// taskOutcome 单个任务的执行结果；ok 为 false 时下游依赖它的任务会被跳过
type taskOutcome struct {
	msg string
	ok  bool
	// skip 表示因依赖未达成就没启动，不算任务本身失败
	skip bool
}

// runConcurrently 并发执行同一层任务，结果按输入顺序返回
func runConcurrently(tasks []Task, fn func(Task) taskOutcome) []taskOutcome {
	results := make([]taskOutcome, len(tasks))
	var wg sync.WaitGroup
	for i, task := range tasks {
		wg.Add(1)
		go func(idx int, t Task) {
			defer wg.Done()
			results[idx] = fn(t)
		}(i, task)
	}
	wg.Wait()
	return results
}

// confirmAlive 确认进程真的跑起来了：命令下发成功但立刻退出（端口被占、bind 失败等）也算启动失败
// 若配置了 readyCheck，则继续轮询直至就绪命令返回 0（或超时/进程提前退出）
func confirmAlive(runner *Runner, task Task) bool {
	if task.Command == "" {
		return true
	}

	deadline := time.Now().Add(startConfirmTimeout)
	alive := false
	for {
		if status, err := runner.GetTaskStatus(task.Name); err == nil && status.Running {
			alive = true
			break
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(startConfirmInterval)
	}

	check := strings.TrimSpace(task.ReadyCheck)
	if !alive || check == "" {
		return alive
	}

	readyDeadline := time.Now().Add(readyCheckTimeout)
	for {
		if err := runner.CheckReady(check); err == nil {
			return true
		}
		if status, err := runner.GetTaskStatus(task.Name); err == nil && !status.Running {
			return false
		}
		if !time.Now().Before(readyDeadline) {
			return false
		}
		time.Sleep(readyCheckInterval)
	}
}

func needsConfirm(task Task, depended map[string]bool) bool {
	return depended[task.Name] || strings.TrimSpace(task.ReadyCheck) != ""
}

// skipRow 渲染因依赖未启动而被跳过的行
func skipRow(task Task, deps []string, nameWidth int) taskOutcome {
	desc := fmt.Sprintf("依赖 %s 未启动", strings.Join(deps, ", "))
	if task.Description != "" {
		desc = task.Description + " · " + desc
	}
	return taskOutcome{msg: taskRowWithDesc(task, "SKIP", "\x1b[90m", desc, nameWidth), skip: true}
}

// failedTasksError 汇总启动失败的任务，供命令返回非 0 退出码
func failedTasksError(names []string) error {
	if len(names) == 0 {
		return nil
	}
	return fmt.Errorf("%d 个任务未能启动: %s", len(names), strings.Join(names, ", "))
}

// 将状态文本按视觉宽度对齐后包裹 ANSI 颜色
func colorPaddedStatus(text, ansiColor string, width int) string {
	padded := runewidth.FillRight(text, width)
	return ansiColor + padded + "\x1b[0m"
}

// 匹配任务名，支持通配符 *
// excludeDisabled 为 true 时，patterns 为空会过滤掉 disabled 的任务
func matchTaskNames(cfg *Config, patterns []string, excludeDisabled bool) []Task {
	if len(patterns) == 0 {
		if excludeDisabled {
			var enabled []Task
			for _, task := range cfg.Tasks {
				if !task.Disabled {
					enabled = append(enabled, task)
				}
			}
			return enabled
		}
		return cfg.Tasks
	}

	var matched []Task
	for _, task := range cfg.Tasks {
		for _, pattern := range patterns {
			if matchTaskName(task.Name, pattern) {
				matched = append(matched, task)
				break
			}
		}
	}
	return matched
}

// 单个任务名是否匹配模式（支持 * 通配符，默认 *pattern* 匹配任意位置）
func matchTaskName(name, pattern string) bool {
	if pattern == "*" {
		return true
	}
	if strings.Contains(pattern, "*") {
		parts := strings.Split(pattern, "*")
		if len(parts) == 2 {
			return strings.HasPrefix(name, parts[0]) && strings.HasSuffix(name, parts[1])
		}
		if len(parts) == 1 {
			return strings.HasPrefix(name, parts[0]) || strings.HasSuffix(name, parts[0])
		}
	}
	return strings.Contains(name, pattern)
}

func listTasks(cfg *Config) error {
	minNameWidth := calcNameWidth(cfg)

	disabledWidth := runewidth.StringWidth("启用")
	headerName := padVisual("名称", minNameWidth)
	headerStatus := padVisual("状态", STATUS_WIDTH)
	headerDisabled := padVisual("启用", disabledWidth)
	fmt.Printf("\x1b[1m%s %s %s 描述\x1b[0m\n", headerName, headerStatus, headerDisabled)

	// 按 runner 目标（含中转链）分组，避免同一目标重复查询
	runners := make(map[string]*Runner)
	taskDest := make(map[string]string, len(cfg.Tasks))
	for _, task := range cfg.Tasks {
		r := NewRunnerForTask(cfg, task)
		runners[r.Dest()] = r
		taskDest[task.Name] = r.Dest()
	}

	statuses, destErrs := collectStatuses(runners)

	for _, task := range cfg.Tasks {
		name := task.Name
		statusStr := colorPaddedStatus("STOPPED", "\x1b[31m", STATUS_WIDTH)
		switch {
		// 查不到状态（ssh 不通等）不能当成已停止
		case destErrs[taskDest[name]] != nil:
			statusStr = colorPaddedStatus("UNKNOWN", "\x1b[33m", STATUS_WIDTH)
		case statuses[name] != nil && statuses[name].Running:
			statusStr = colorPaddedStatus("RUNNING", "\x1b[32m", STATUS_WIDTH)
		}

		desc := task.Description
		if desc == "" {
			desc = "-"
		}

		disabledStr := padVisual("✅", disabledWidth)
		if task.Disabled {
			disabledStr = padVisual("❌", disabledWidth)
		}

		fmt.Printf("%s %s %s %s\n", padVisual(name, minNameWidth), statusStr, disabledStr, desc)
	}

	fmt.Println()

	// 查询失败的目标单独提示，避免失败被静默吞掉
	var failedDests []string
	for dest := range destErrs {
		failedDests = append(failedDests, dest)
	}
	sort.Strings(failedDests)
	for _, dest := range failedDests {
		target := dest
		if target == "" {
			target = "local"
		}
		fmt.Fprintf(os.Stderr, "\x1b[33m警告\x1b[0m 查询 %s 失败: %s（详见 ~/.tmux-tasks.log）\n", target, summarizeErr(destErrs[dest]))
	}
	return nil
}

// collectStatuses 并发查询各目标的状态；失败的目标单独返回，供调用方区分"不存在"与"查不到"
func collectStatuses(runners map[string]*Runner) (map[string]*TaskStatus, map[string]error) {
	var wg sync.WaitGroup
	var mu sync.Mutex
	statuses := make(map[string]*TaskStatus)
	destErrs := make(map[string]error)

	for dest, runner := range runners {
		wg.Add(1)
		go func(dest string, r *Runner) {
			defer wg.Done()
			sts, err := r.GetAllTaskStatus()

			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				destErrs[dest] = err
				return
			}
			for k, v := range sts {
				statuses[k] = v
			}
		}(dest, runner)
	}
	wg.Wait()

	return statuses, destErrs
}

// summarizeErr 把 ssh 的多行错误压成一行摘要
func summarizeErr(err error) string {
	for _, line := range strings.Split(err.Error(), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "Warning: Permanently added") {
			continue
		}
		runes := []rune(line)
		if len(runes) > 160 {
			return string(runes[:160]) + "…"
		}
		return line
	}
	return "未知错误"
}

func handleStart(cfg *Config, args []string) error {
	matchedTasks := matchTaskNames(cfg, args, true)
	if len(matchedTasks) == 0 && len(args) > 0 {
		return fmt.Errorf("没有匹配的任务: %s", strings.Join(args, ", "))
	}
	if err := stopMissingTasks(cfg); err != nil {
		return err
	}
	if len(matchedTasks) == 0 {
		fmt.Println("没有可启动的任务")
		return nil
	}
	return startTasks(cfg, matchedTasks)
}

func handleStop(cfg *Config, args []string) error {
	matchedTasks := matchTaskNames(cfg, args, true)
	if len(matchedTasks) == 0 {
		if len(args) > 0 {
			return fmt.Errorf("没有匹配的任务: %s", strings.Join(args, ", "))
		}
		return stopAllTasks(cfg)
	}
	return stopTasks(cfg, matchedTasks)
}

func handleRestart(cfg *Config, args []string) error {
	matchedTasks := matchTaskNames(cfg, args, true)
	if len(matchedTasks) == 0 && len(args) > 0 {
		return fmt.Errorf("没有匹配的任务: %s", strings.Join(args, ", "))
	}
	if err := stopMissingTasks(cfg); err != nil {
		return err
	}
	if len(matchedTasks) == 0 {
		return restartAllTasks(cfg)
	}
	return restartTasks(cfg, matchedTasks)
}

func stopMissingTasks(cfg *Config) error {
	runners := make(map[string]*Runner)
	taskNames := make(map[string]map[string]bool)
	for _, task := range cfg.Tasks {
		runner := NewRunnerForTask(cfg, task)
		dest := runner.Dest()
		runners[dest] = runner
		if taskNames[dest] == nil {
			taskNames[dest] = make(map[string]bool)
		}
		taskNames[dest][task.Name] = true
	}
	if len(runners) == 0 {
		runner := NewRunnerForTask(cfg, Task{})
		runners[runner.Dest()] = runner
	}

	for dest, runner := range runners {
		target := dest
		if target == "" {
			target = "local"
		}
		windows, err := runner.ListWindows()
		if err != nil {
			return fmt.Errorf("查询 %s 的 tmux 窗口失败: %w", target, err)
		}
		for _, name := range windows {
			if taskNames[dest][name] {
				continue
			}
			if err := runner.StopTask(name); err != nil {
				return fmt.Errorf("停止 %s 的遗留任务 %s 失败: %w", target, name, err)
			}
			fmt.Printf("已停止遗留任务: %s (%s)\n", name, target)
		}
	}
	return nil
}

func handleStatus(cfg *Config, args []string) error {
	matchedTasks := matchTaskNames(cfg, args, true)
	if len(matchedTasks) == 0 {
		if len(args) > 0 {
			return fmt.Errorf("没有匹配的任务: %s", strings.Join(args, ", "))
		}
		return listTasks(cfg)
	}
	return statusTasks(cfg, matchedTasks)
}

func handleLogs(cfg *Config, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("请指定任务名称")
	}

	follow := false
	var taskNames []string
	for _, arg := range args {
		if arg == "-f" || arg == "--follow" {
			follow = true
		} else {
			taskNames = append(taskNames, arg)
		}
	}

	if len(taskNames) == 0 {
		return fmt.Errorf("请指定任务名称")
	}

	matchedTasks := matchTaskNames(cfg, taskNames, true)
	if len(matchedTasks) == 0 {
		return fmt.Errorf("没有匹配的任务: %s", strings.Join(taskNames, ", "))
	}

	return logsTasks(cfg, matchedTasks, follow)
}

func startTasks(cfg *Config, tasks []Task) error {
	levels, err := resolveDependencyLevels(cfg, tasks)
	if err != nil {
		return err
	}

	nameWidth := calcNameWidth(cfg)
	depended := cfg.dependedTasks()
	printTaskHeader(nameWidth)

	return runLevels(levels, nameWidth, func(task Task) taskOutcome {
		return startOneTask(cfg, task, depended, nameWidth)
	})
}

// runLevels 按依赖层级执行：层内并发、层间串行；依赖未达成的任务跳过并阻断其下游
func runLevels(levels [][]Task, nameWidth int, run func(Task) taskOutcome) error {
	blocked := make(map[string]bool)
	var failed []string

	for _, level := range levels {
		outcomes := runConcurrently(level, func(task Task) taskOutcome {
			if deps := blockedDeps(task, blocked); len(deps) > 0 {
				return skipRow(task, deps, nameWidth)
			}
			return run(task)
		})

		for i, outcome := range outcomes {
			fmt.Print(outcome.msg)
			if outcome.ok {
				continue
			}
			blocked[level[i].Name] = true
			if !outcome.skip {
				failed = append(failed, level[i].Name)
			}
		}
	}

	fmt.Println()
	return failedTasksError(failed)
}

func startAllTasks(cfg *Config) error {
	var enabled []Task
	for _, task := range cfg.Tasks {
		if !task.Disabled {
			enabled = append(enabled, task)
		}
	}
	return startTasks(cfg, enabled)
}

// startOneTask 启动任务；被依赖的任务需确认进程存活，否则连带下游一起算失败
func startOneTask(cfg *Config, task Task, depended map[string]bool, nameWidth int) taskOutcome {
	runner := NewRunnerForTask(cfg, task)
	confirm := needsConfirm(task, depended)

	status, err := runner.GetTaskStatus(task.Name)
	if err != nil {
		WriteLog("Task %s status check failed: %v", task.Name, err)
		return taskOutcome{msg: taskRowWithDesc(task, "FAILED", "\x1b[31m", "状态查询失败", nameWidth)}
	}

	if status.Exists {
		if status.Running {
			return taskOutcome{ok: true, msg: taskRowWithDesc(task, "RUNNING", "\x1b[32m", "正在运行", nameWidth)}
		}
		if err := runner.RestartTask(task); err != nil {
			WriteLog("Task %s failed to restart: %v", task.Name, err)
			return taskOutcome{msg: taskRowWithDesc(task, "FAILED", "\x1b[31m", "启动失败", nameWidth)}
		}
		if confirm && !confirmAlive(runner, task) {
			WriteLog("Task %s exited right after restart", task.Name)
			return taskOutcome{msg: taskRowWithDesc(task, "FAILED", "\x1b[31m", "重启后进程未存活", nameWidth)}
		}
		return taskOutcome{ok: true, msg: taskRowWithDesc(task, "RESTARTED", "\x1b[33m", "已重启", nameWidth)}
	}

	if err := runner.StartTask(task); err != nil {
		WriteLog("Task %s failed to start: %v", task.Name, err)
		return taskOutcome{msg: taskRowWithDesc(task, "FAILED", "\x1b[31m", "启动失败", nameWidth)}
	}
	if confirm && !confirmAlive(runner, task) {
		WriteLog("Task %s exited right after start", task.Name)
		return taskOutcome{msg: taskRowWithDesc(task, "FAILED", "\x1b[31m", "进程未存活（命令已下发后退出）", nameWidth)}
	}
	return taskOutcome{ok: true, msg: taskRowWithDesc(task, "STARTED", "\x1b[32m", "已启动", nameWidth)}
}

func stopTasks(cfg *Config, tasks []Task) error {
	var wg sync.WaitGroup
	for _, task := range tasks {
		wg.Add(1)
		go func(t Task) {
			defer wg.Done()
			if err := stopOneTask(cfg, t.Name); err != nil {
				fmt.Fprintf(os.Stderr, "停止 %s 失败: %v\n", t.Name, err)
			}
		}(task)
	}
	wg.Wait()
	return nil
}

func stopAllTasks(cfg *Config) error {
	return stopTasks(cfg, cfg.Tasks)
}

func stopOneTask(cfg *Config, name string) error {
	task, ok := cfg.GetTask(name)
	if !ok {
		return fmt.Errorf("任务 %s 不存在", name)
	}

	runner := NewRunnerForTask(cfg, task)
	fmt.Printf("停止任务: %s\n", name)
	if err := runner.StopTask(name); err != nil {
		return err
	}
	fmt.Printf("任务 %s 已停止\n", name)
	return nil
}

func restartTasks(cfg *Config, tasks []Task) error {
	selected := make(map[string]bool, len(tasks))
	for _, task := range tasks {
		selected[task.Name] = true
	}

	levels, err := resolveDependencyLevels(cfg, tasks)
	if err != nil {
		return err
	}

	nameWidth := calcNameWidth(cfg)
	depended := cfg.dependedTasks()
	printTaskHeader(nameWidth)

	return runLevels(levels, nameWidth, func(task Task) taskOutcome {
		if selected[task.Name] {
			return restartOneTask(cfg, task, depended, nameWidth)
		}
		// 只是作为依赖被带入：在运行就复用，没运行才启动
		return ensureRunningTask(cfg, task, depended, nameWidth)
	})
}

// ensureRunningTask 只保证任务在运行，避免仅为满足依赖而重启；若窗口已残留则清理重启
func ensureRunningTask(cfg *Config, task Task, depended map[string]bool, nameWidth int) taskOutcome {
	runner := NewRunnerForTask(cfg, task)
	status, err := runner.GetTaskStatus(task.Name)
	if err != nil {
		WriteLog("Check dependency %s status failed: %v", task.Name, err)
		return taskOutcome{msg: taskRowWithDesc(task, "FAILED", "\x1b[31m", "依赖状态查询失败", nameWidth)}
	}
	if status.Exists {
		if status.Running {
			return taskOutcome{ok: true, msg: taskRow(task, "RUNNING", "\x1b[32m", nameWidth)}
		}
		if err := runner.RestartTask(task); err != nil {
			WriteLog("Restart dead dependency %s failed: %v", task.Name, err)
			return taskOutcome{msg: taskRowWithDesc(task, "FAILED", "\x1b[31m", "依赖启动失败", nameWidth)}
		}
		if needsConfirm(task, depended) && !confirmAlive(runner, task) {
			WriteLog("Dependency %s exited right after restart", task.Name)
			return taskOutcome{msg: taskRowWithDesc(task, "FAILED", "\x1b[31m", "依赖进程未存活", nameWidth)}
		}
		return taskOutcome{ok: true, msg: taskRow(task, "STARTED", "\x1b[32m", nameWidth)}
	}
	if err := runner.StartTask(task); err != nil {
		WriteLog("Start dependency %s failed: %v", task.Name, err)
		return taskOutcome{msg: taskRowWithDesc(task, "FAILED", "\x1b[31m", "依赖启动失败", nameWidth)}
	}
	if needsConfirm(task, depended) && !confirmAlive(runner, task) {
		WriteLog("Dependency %s exited right after start", task.Name)
		return taskOutcome{msg: taskRowWithDesc(task, "FAILED", "\x1b[31m", "依赖进程未存活", nameWidth)}
	}
	return taskOutcome{ok: true, msg: taskRow(task, "STARTED", "\x1b[32m", nameWidth)}
}

// restartOneTask 重启单个任务；disabled 任务仅在正在运行时重启，未运行则忽略（不把它拉起来）
func restartOneTask(cfg *Config, task Task, depended map[string]bool, nameWidth int) taskOutcome {
	row := func(status, color string) string {
		return taskRow(task, status, color, nameWidth)
	}

	runner := NewRunnerForTask(cfg, task)
	if task.Disabled {
		status, err := runner.GetTaskStatus(task.Name)
		switch {
		case err != nil:
			// 状态查不到时不擅自拉起禁用任务
			WriteLog("Restart skipped for disabled task %s: %v", task.Name, err)
			return taskOutcome{msg: row("UNKNOWN", "\x1b[33m")}
		case !status.Running:
			return taskOutcome{ok: true, msg: row("SKIP", "\x1b[90m")}
		}
	}

	if err := runner.RestartTask(task); err != nil {
		WriteLog("Restart failed for %s: %v", task.Name, err)
		return taskOutcome{msg: row("FAILED", "\x1b[31m")}
	}
	if needsConfirm(task, depended) && !confirmAlive(runner, task) {
		WriteLog("Task %s exited right after restart", task.Name)
		return taskOutcome{msg: taskRowWithDesc(task, "FAILED", "\x1b[31m", "重启后进程未存活", nameWidth)}
	}
	return taskOutcome{ok: true, msg: row("OK", "\x1b[32m")}
}

func restartAllTasks(cfg *Config) error {
	return restartTasks(cfg, cfg.Tasks)
}

func statusTasks(cfg *Config, tasks []Task) error {
	for _, task := range tasks {
		if err := statusOneTask(cfg, task.Name); err != nil {
			fmt.Fprintf(os.Stderr, "查看 %s 状态失败: %v\n", task.Name, err)
		}
		fmt.Println()
	}
	return nil
}

func statusOneTask(cfg *Config, name string) error {
	task, ok := cfg.GetTask(name)
	if !ok {
		return fmt.Errorf("任务 %s 不存在", name)
	}

	runner := NewRunnerForTask(cfg, task)
	status, err := runner.GetTaskStatus(name)
	if err != nil {
		return err
	}

	fmt.Printf("任务: %s\n", name)
	if task.Description != "" {
		fmt.Printf("描述: %s\n", task.Description)
	}
	if task.Command != "" {
		fmt.Printf("命令: %s\n", task.Command)
	}
	if task.Cwd != "" {
		fmt.Printf("工作目录: %s\n", task.Cwd)
	}
	if len(task.DependsOn) > 0 {
		fmt.Printf("依赖: %s\n", strings.Join(task.DependsOn, ", "))
	}

	running := "已停止"
	if status.Running {
		running = "运行中"
	}
	fmt.Printf("状态: %s\n", running)

	return nil
}

func logsTasks(cfg *Config, tasks []Task, follow bool) error {
	if follow {
		return logsTasksFollow(cfg, tasks)
	}
	return logsTasksNoFollow(cfg, tasks)
}

func logsTasksNoFollow(cfg *Config, tasks []Task) error {
	var wg sync.WaitGroup
	for _, task := range tasks {
		wg.Add(1)
		go func(t Task) {
			defer wg.Done()
			logs, err := getTaskLogs(cfg, t.Name, 100)
			if err != nil {
				fmt.Fprintf(os.Stderr, "获取 %s 日志失败: %v\n", t.Name, err)
				return
			}
			fmt.Printf("=== %s ===\n%s\n", t.Name, logs)
		}(task)
	}
	wg.Wait()
	return nil
}

func logsTasksFollow(cfg *Config, tasks []Task) error {
	if len(tasks) > 1 {
		return fmt.Errorf("-f 模式只能跟随单个任务，当前匹配到 %d 个任务", len(tasks))
	}
	return followTaskLogs(cfg, tasks[0].Name)
}

func getTaskLogs(cfg *Config, name string, lines int) (string, error) {
	task, ok := cfg.GetTask(name)
	if !ok {
		return "", fmt.Errorf("任务 %s 不存在", name)
	}

	runner := NewRunnerForTask(cfg, task)
	logs, err := runner.GetTaskLogs(name, lines)
	if err != nil {
		return "", err
	}

	linesStr := strings.Split(strings.ReplaceAll(logs, "\r\n", "\n"), "\n")
	for len(linesStr) > 0 {
		clean := strings.ReplaceAll(linesStr[len(linesStr)-1], "\x1b[0m", "")
		clean = strings.ReplaceAll(clean, "\x1b[K", "")
		clean = strings.ReplaceAll(clean, "\x1b[m", "")
		clean = strings.TrimSpace(clean)
		if clean == "" {
			linesStr = linesStr[:len(linesStr)-1]
		} else {
			break
		}
	}

	return strings.Join(linesStr, "\n"), nil
}

func followTaskLogs(cfg *Config, name string) error {
	task, ok := cfg.GetTask(name)
	if !ok {
		return fmt.Errorf("任务 %s 不存在", name)
	}

	runner := NewRunnerForTask(cfg, task)
	return runner.FollowTaskLogs(name)
}
