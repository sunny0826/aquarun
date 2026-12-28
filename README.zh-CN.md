# aquarun

[English](README.md)

在 Apple Silicon Mac 上，将原生 macOS GUI 测试、XCUITest 与真机 Metal GPU 任务投递到本机第二用户的离屏 Aqua 虚拟桌面执行——不抢主屏鼠标、键盘焦点、输入法和窗口，且不修改目标 Git 仓库。

纯 Go 单文件静态二进制（`CGO_ENABLED=0`，无运行时依赖），适用于日常开发 Mac、AI Coding Agent 及 macOS 自托管 GitHub Actions Runner。

## 快速上手

### 1. 安装

```bash
curl -fsSL https://raw.githubusercontent.com/sunny0826/aquarun/main/install.sh | bash
```

也可使用 `CGO_ENABLED=0 go install github.com/sunny0826/aquarun/cmd/aquarun@latest`，或从 [GitHub Releases](https://github.com/sunny0826/aquarun/releases) 下载。

### 2. 首次初始化

```bash
aquarun init
```

`aquarun init` 会检查前置条件（本地用户 `e2e`、屏幕共享、远程登录），配置回环 SSH 与 `~/.config/aquarun/config.json`，安装 Agent 规则与 Skill，拉起第二桌面登录窗口（选 **「登录为你自己」** 后最小化），并验证 Metal GPU。如需交给 AI Agent 引导完成，见下方 [Agent 操作指南](#agent-操作指南)。

### 3. 日常使用

```bash
aquarun connect              # 重启 Mac 后跑一次，重连离屏虚拟桌面
aquarun check                # 快速体检（Aqua 会话 + SSH + Metal GPU）
aquarun xcodebuild test -scheme MyAppUITests -destination platform=macOS
aquarun peek                 # 实时打开离屏桌面查看或排查 UI 失败
aquarun status               # 概览会话、配置与 Agent 接入状态（支持 --json）
aquarun doctor               # 逐项环境诊断并输出修复命令（支持 --json）
```

常用运行参数：
- `--preserve-path <dir>`：跨次同步保留构建/缓存目录，并向主账号回传 ACL。
- `--sync-back <dir>`：运行结束后（含失败时）将产物或截图同步回宿主工作区。
- `--stage-asset ENV=/local/path`：通过 APFS CoW 零拷贝暴露本机大模型或大测试夹具。

持久化配置用 `aquarun config`，清理共享缓存用 `aquarun clean`，升级用 `aquarun upgrade`，完整参数见 `aquarun --help`。

## Agent 操作指南

Skill 与全局规则已内嵌在 `aquarun` 二进制中（源码见 [skills/aquarun/SKILL.md](skills/aquarun/SKILL.md) 与 [rules/aquarun.md](rules/aquarun.md)）。

### 一键接入本机 Agent

```bash
aquarun install-agent            # 自动识别并接入 Antigravity / Codex / Claude Code
aquarun install-agent --dry-run  # 仅预览将写入的文件
```

（`aquarun init` 默认会自动执行此步骤，可加 `--skip-agent` 跳过。）

### Agent 执行约束

- **先体检，禁止静默抢屏**：跑 GUI / XCUITest / Metal 测试前必须先执行 `aquarun check`；检查失败时，未经用户明确同意不得退回前台执行。
- **无头单测直接跑**：不打开窗口的纯无头单元测试跳过 `aquarun`。
- **禁止阻塞与索要密钥**：不要在非 TTY 环境运行交互式 `aquarun init`，不要代跑 `sudo`，不要在对话中索要系统密码或长期 GitHub PAT。
- **不污染目标仓库**：禁止把本机离屏用户名、SSH 密钥或机器专用脚本提交进业务仓库。

### 标准操作流程

**1. 首次安装与初始化（非交互）**
1. 若 `command -v aquarun` 不存在，先用 `install.sh` 安装二进制。
2. 执行 `aquarun init --non-interactive --json`。
3. 按 `next_actions` 每次只让用户配合一步，每完成一步重新执行 `aquarun init --non-interactive --json`：
   - `kind == "user_sudo"`：将字段中的精确 `command` 交给用户在终端执行。
   - `kind == "system_settings"`：运行 `open "<pane_url>"`，告知用户需要开启的 `missing` 开关。
   - `kind == "connect_gui"`：运行 `aquarun connect --wait 0`，请用户登录并选择 **「登录为你自己」** 后最小化。
4. 待 `ready` 为 `true` 后，执行 `aquarun check` 端到端验证。

**2. 离屏执行 UI / Metal 测试**
1. 执行 `aquarun check`。
2. 退出码为 `0` 时，执行 `aquarun [--preserve-path <dir>] [--sync-back <dir>] [--stage-asset ENV=/path] -- <测试命令>`。
3. 非 `0` 时，用 `aquarun status --json` 或 `aquarun doctor --json` 定位原因；若仅重启后离屏会话离线，运行 `aquarun connect --wait 0` 引导用户重连。

**3. 管理 macOS GitHub Runner**
1. 先只读盘点：`aquarun runner plan --json`。
2. 向用户说明将使用的模式（`offscreen`/`host`）、目标用户、安装目录、是否原地接管旧 Runner、鉴权来源（`gh` 或环境变量 token）以及回滚命令，确认后再执行变更。
3. 幂等拉起：`aquarun runner up [owner/repo] --actor agent --json`。
4. 返回 JSON 回执、状态与回滚命令，并提示用户可用 `aquarun runner ui` 查看实时状态与审计日志。

## GitHub Actions 与自托管 Runner

使用内置 Composite Action（[`action.yml`](action.yml)），一份 workflow 自动适配云端 `macos-*`、专用 Mac mini 和主力开发机自托管 Runner：

```yaml
- id: ui-e2e
  uses: sunny0826/aquarun@v0.3.2
  with:
    run: xcodebuild test -scheme MyAppUITests -destination platform=macOS
    preserve-paths: build,DerivedData
    unavailable-exit-code: "75"
```

已配置且离屏会话在线时自动离屏执行（`outputs.mode == offscreen`）；重启后离线时返回 `75` 而不抢屏（`outputs.mode == unavailable`）；未配置的 Runner 直接前台运行（`outputs.mode == foreground`）。设置 `auto-install: "true"` 可在缺失时自动安装。

同一二进制也支持管理本机自托管 Runner：

```bash
aquarun runner plan --json               # 只读盘点受管/旧 Runner 与鉴权现状
aquarun runner up [owner/repo]           # 一键幂等启动、原地接管或新注册（默认读 git origin）
aquarun runner list --discover --remote  # 查看受管与未纳管 Runner
aquarun runner doctor --json             # Runner 环境诊断
aquarun runner ui                        # 本机 127.0.0.1 可视化看板与审计流
```

更多子命令（`add`、`adopt`、`detach`、`update`、`clean`、`logs`、`remove`、`history`）与多离屏用户参数见 `aquarun runner --help`。

## 边界与许可

- **适用范围**：面向个人 Apple Silicon 开发机，不适用于多租户服务器；SSH 仅连 `127.0.0.1` 并使用独立密钥与 `0600` 权限配置。
- **XCUITest 遮罩**：运行 XCUITest 期间，受 SIP 保护的 `AutomationModeUI` 会显示「自动化正在运行」半透明提示（不拦截键鼠与焦点）。若无需真机 Metal 且要求零遮罩，请改用无头 Tart VM。
- **硬件共享**：重型 Metal 计算仍与主桌面共享统一内存与 GPU 算力。
- **开源许可**：[MIT](LICENSE)。
