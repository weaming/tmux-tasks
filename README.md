# tmux-tasks

命令行管理 tmux 后台任务

## 安装

```bash
bash build.sh
```

## 配置

创建 `tasks.yaml`：

```yaml
machine:
  ssh: hk
  jump: bastion      # 可选，经中转机访问 machine.ssh

tasks:
  webhook:
    command: ~/bin/webhook -c ~/.dotfiles/env/weaming-hooks.yaml
    description: webhook 服务

  v2ray-profiles:
    command: markdir -no-index '/'
    cwd: ~/my-docs
    description: 文档管理

  inner-api:
    ssh: 10.0.0.8    # 内网机器，经 bastion 中转
    command: ./api

  worker:
    command: ./worker
    dependsOn: [webhook, inner-api]   # 先起依赖，再起自己
```

## 使用

```bash
tmux-tasks list             # 列出任务
tmux-tasks start            # 启动所有任务
tmux-tasks start <name>     # 启动指定任务
tmux-tasks stop             # 停止所有任务
tmux-tasks stop <name>      # 停止指定任务
tmux-tasks restart          # 重启所有任务
tmux-tasks logs <name>      # 查看日志
```

`start`、`restart`、`autostart` 会先清理同一 tmux session 中不在当前配置里的窗口。多个 profile 共用 session 时，清理范围也会跨 profile；可用 `TMUX_SESSION_NAME` 为各 profile 分配独立 session。

SSH 连接复用完全交给 `~/.ssh/config`（`ControlMaster` / `ControlPath`），因此能直接复用你交互 shell 里已有的 ControlMaster。

## 环境变量

- `TMUX_TASKS` - 配置文件路径

## 任务配置

| 字段        | 说明                                                     |
| ----------- | -------------------------------------------------------- |
| command     | 执行的命令                                               |
| cwd         | 工作目录                                                 |
| env         | 环境变量                                                 |
| ssh         | 目标主机，`local` 表示本机；未设置时用 `machine.ssh`     |
| jump        | 中转机，`hk` 或 `[hk, hk2]`，生成 `ssh -J`；`[]` 表示直连 |
| autoStart   | `autostart` 命令是否启动该任务                           |
| disabled    | 排除在全部/通配符操作之外；`restart` 时仅在运行中才重启   |
| dependsOn   | 依赖的任务，`name` 或 `[a, b]`；启动顺序见下             |
| description | 描述（可简写为 `desc`）                                  |

## 依赖

`start`、`restart`、`autostart` 都按依赖顺序推进：

- 被选中的任务会连带启动它的传递依赖；依赖已在运行则直接复用，不重启。
- 依赖分层：同一层互不依赖的任务并发启动，层与层之间严格先后。例如 `net → db → api` 会分三轮。
- `dependsOn` 指向不存在的任务、自依赖或成环时，加载配置直接报错。
- 被依赖的 `disabled` 任务不会被拉起，只记日志跳过。
- `restart` 只重启点名（含通配符命中）的任务；作为依赖被带入但未点名的任务只在未运行时启动。
- 被依赖的任务启动后会短暂确认进程存活（约 2.5s 内轮询），命令下发成功但立刻退出（端口被占、`bind` 失败等）判为 `FAILED`；没人依赖的任务不做该确认，一次性命令不会被误判。
- 依赖没能启动时，依赖它的任务显示 `SKIP`（描述里注明是哪个依赖），它的下游同样跳过，命令以非 0 退出码结束。

## SSH 中转

经中转机（跳板机）访问内网机器，`jump` 会转换为 `ssh -J`，支持多级：

```yaml
machine:
  jump: hk            # 所有任务默认经 hk 中转

tasks:
  inner:
    ssh: prod
    jump: [hk, hk2]   # 任务级覆盖：hk → hk2 → prod
  direct:
    ssh: prod
    jump: []          # 显式直连，忽略 machine.jump
```

同时自动启用：

- `BatchMode=yes` 与 `ConnectTimeout=10`，非交互命令不会卡在密码/指纹交互上
- 有中转时 `-A` 转发 ssh-agent，供后续跳数使用本地密钥
