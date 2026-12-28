# aquarun

[English](README.md)

在 Apple Silicon Mac 上，将原生 macOS GUI 测试、XCUITest 与 **真机 Metal GPU** 推理测试投递到本机第二用户的离屏 Aqua 虚拟桌面执行——不抢主屏鼠标、键盘焦点、输入法和窗口，且无需修改任何目标 Git 仓库。

纯 Go 零第三方依赖单文件静态二进制（`CGO_ENABLED=0`，主账号与测试账号均无需 Python/Node 运行时），专为日常开发 Mac 以及 AI Coding Agent（Claude Code / Codex / Antigravity）在后台跑原生桌面 E2E 测试设计。

## 为什么不用虚拟机或虚拟副屏？

| 方案 | 真机 Apple Silicon Metal GPU | 不抢主屏鼠标/焦点 | 无需额外硬件 | 无「自动化正在运行」遮罩 |
| :--- | :---: | :---: | :---: | :---: |
| **`aquarun`（第二用户 Aqua 虚拟桌面）** | ✅ | ✅ | ✅ | ❌（仅 XCUITest 期间） |
| **macOS 虚拟机（Tart / UTM）** | ❌（半虚拟化 GPU） | ✅ | ✅ | ✅ |
| **HDMI 欺骗器 / BetterDisplay 虚拟副屏** | ✅ | ❌（共享键鼠与剪贴板） | ✅ | ❌ |
| **另一台 Mac（Mac mini）** | ✅ | ✅ | ❌ | ✅ |

### 能力边界（提前说清）

- **能解决**：应用弹窗、点击、键盘焦点、输入法切换、剪贴板、截屏/录屏全部隔离在第二用户的独立 `WindowServer` / `Aqua` 会话内；支持 APFS Copy-on-Write 零拷贝传大模型（`--stage-asset`）；对目标项目仓库 0 侵入。
- **无法去掉**：跑 **XCUITest** 时，macOS 受 SIP 保护的系统组件 `AutomationModeUI` 会在整机显示「自动化正在运行」半透明提示遮罩（不拦截键鼠，测试结束自动消失）。如果你不需要真机 Metal 计算且希望彻底零遮罩，请改用无头 Tart macOS VM。
- **硬件共享**：重型 Metal GPU 推理测试仍会与主桌面共享统一内存与 GPU 算力。

## 3 步极速上手

### 第 1 步：一次性系统设置（约 30 秒）
- **系统设置 → 用户与群组**：新建本地用户 `e2e`（跑 Xcode / XCUITest 建议选管理员）。
- **系统设置 → 通用 → 共享**：打开 **屏幕共享（Screen Sharing）** 和 **远程登录（SSH）**，允许 `e2e` 访问。

### 第 2 步：一行安装并初始化（无需 Go 环境）

直接下载经 SHA-256 校验的预编译静态二进制并启动引导初始化：

```bash
curl -fsSL https://raw.githubusercontent.com/sunny0826/aquarun/main/install.sh | bash
aquarun init
```

*(也可 `CGO_ENABLED=0 go install github.com/sunny0826/aquarun/cmd/aquarun@latest && aquarun init`，或从 [GitHub Releases](https://github.com/sunny0826/aquarun/releases) 手动下载。)*

`aquarun init` 会一步自动串起所有配置：
- 校验 `e2e` 用户、SSH（:22）和屏幕共享（:5900），缺哪项自动帮你弹开对应系统设置页；
- 自动生成本机专用回环密钥 `~/.ssh/id_e2e_local` 并完成免密授权；
- 自动写入 `0600` 权限的 `~/.config/aquarun/config.json`；
- 按需询问开启 `DevToolsSecurity` 与 `Automation Mode`（不跑 XCUITest 可加 `--skip-xcuitest` 跳过）；
- 自动把内嵌的 Agent Skill 与全局规则装进本机已检测到的 Antigravity / Codex / Claude Code（可加 `--skip-agent` 跳过）；
- 自动拉起虚拟桌面登录窗口（选择 **「登录为你自己」** 后最小化，不要注销），等会话就绪后自动跑 `aquarun doctor` 验证真机 Metal GPU。

> 若自带屏幕共享客户端仍拦截回环，可用 TigerVNC Viewer 直连 `127.0.0.1:5900` 并选择 **「登录为你自己」**。

### 第 3 步：日常使用
```bash
# 重启 Mac 后跑一次：免密建隧道、拉起虚拟桌面并等待就绪
aquarun connect

# 0.2 秒极速总览（会话、SSH、配置与 Agent 接入状态，支持 --json）
aquarun status
aquarun status --json

# 排查 UI 失败时 0.5 秒弹开后台虚拟桌面实时看画面
aquarun peek

# 命令行管理配置（不用手改 JSON）
aquarun config show
aquarun config add-preserve studio/build
aquarun config add-extra-path ~/flutter/bin

# 查看或清理共享缓存目录（/Users/Shared/aquarun）
aquarun clean --dry-run
aquarun clean             # 清理临时 runs、assets、旧版本二进制
aquarun clean --all       # 连同同步的工作区一并清理

# 自检或一键升级到最新 SHA-256 校验过的 GitHub Release
aquarun upgrade --check
aquarun upgrade

# 1 秒快速体检（Aqua 会话 + SSH + Metal GPU）
aquarun check

# 逐项环境诊断（哪项红直接给修复命令，支持 --json）
aquarun doctor

# 在任意项目根目录直接前缀 aquarun（不限技术栈：Xcode/Swift、Rust/Tauri、Electron/Playwright、Python/MLX、Go、Flutter、mise 等）
aquarun xcodebuild test -scheme MyAppUITests -destination platform=macOS
aquarun cargo test --test ui_e2e
aquarun pnpm test:e2e
aquarun uv run pytest tests/ui/

# 保留编译缓存与测试产物目录（跑完自动向主账号回传 ACL，方便直接看截图和 xcresult）
aquarun --preserve-path build -- xcodebuild test -scheme MyAppUITests -destination platform=macOS

# 通过 APFS CoW 零拷贝桥接本机大模型或大测试夹具
aquarun --stage-asset MODEL_PATH=/path/to/model.gguf -- uv run pytest tests/ui/

# 追加自定义 SDK 工具目录（也可写入 ~/.config/aquarun/config.json 的 extra_paths）
aquarun --extra-path ~/flutter/bin -- flutter test integration_test/
```

> 后台会话会自动探测并加入常见 macOS 开发工具链目录（`~/.cargo/bin`、`~/go/bin`、`~/.volta/bin`、`~/.asdf/shims`、`~/.pyenv/shims`、`~/.rbenv/shims`、`~/.local/share/mise/shims`、`~/.local/bin`、`/opt/homebrew/bin`）；若项目含 `mise.toml` 且已装 `mise` 也会自动同步环境（可用 `--no-mise` 关闭）。

## GitHub Actions 与自托管 Runner 集成

仓库内置零依赖 Composite Action（[`action.yml`](action.yml)）和 `aquarun auto` 子命令，一份 workflow 自动兼容**云端 `macos-15`、专用 Mac mini、以及你平时在用的主力 Mac 自托管 Runner**：

```yaml
- id: ui-e2e
  uses: sunny0826/aquarun@v0.3.1
  with:
    run: xcodebuild test -scheme MyAppUITests -destination platform=macOS
    preserve-paths: build,DerivedData
    unavailable-exit-code: "75"
```

- **云端 Runner / 专用 Mac mini**（未装 `aquarun` 或未配置）：透明直跑原命令（`outputs.mode == foreground`，零开销）；
- **主力开发机自托管 Runner**（已配置且 `e2e` 在线）：自动切到离屏 `gui/<uid>` 跑测（`outputs.mode == offscreen`）；
- **主力机刚重启尚未重连**（已配置但 `e2e` 离线）：绝不抢屏，返回退出码 `75`（`outputs.mode == unavailable`），方便 CI 自动回退云端 Runner；
- **按需自动安装**：设置 `auto-install: "true"` 后，若 macOS Runner 尚未安装 `aquarun`，会自动下载经 SHA-256 校验的 Release 二进制（默认跟随 `@vX.Y.Z` Action tag，否则拉取最新版，可用 `aquarun-version` 指定如 `"v0.3.1"` 或 `"latest"`）。

> 无人值守专用 Mac mini 仍推荐「关闭 FileVault + 单用户自动登录 + HDMI 欺骗器 + `LaunchAgent` 跑 Runner」，可实现重启 100% 自动恢复。

### macOS GitHub Runner 管理（`aquarun runner`）

`aquarun` 同样提供单二进制管理本机自托管 GitHub Actions Runner：

```bash
aquarun runner up                            # 在项目目录一键幂等拉起（自动从 git origin 推导仓库）
aquarun runner up owner/repo --actor agent --json
aquarun runner up https://github.com/org/repo --wait-online 30
aquarun runner plan --json                 # 只读盘点：受管 runner、未纳管旧 plist、Aqua/GitHub 鉴权现状
aquarun runner add --url https://github.com/org/repo --actor agent --json
aquarun runner adopt --actor agent --json /path/to/existing-runner
aquarun runner detach <id>                  # 解除托管，保留 GitHub 注册与本地目录
aquarun runner list --discover --remote --json
aquarun runner update --all --check
aquarun runner clean --all --work --dry-run
aquarun config add-user e2e2 --ssh-key ~/.ssh/id_e2e2   # 绑定多个离屏用户
aquarun runner up --mode offscreen --user e2e2           # 在指定离屏用户上拉起 runner
aquarun runner doctor --json
aquarun runner ui                           # 本机回环看板 + 操作审计流
```

- **一键幂等拉起**：`aquarun runner up` 在项目目录零参数即可从 git `origin` 推导目标仓库，也可传 `owner/repo` 或完整 URL；已运行受管 runner 直接复用，已停止则自动启动，发现唯一同仓库旧 runner 原地无损接管，否则自动下载校验并注册。支持 `--dry-run`、`--no-adopt`、`--no-connect`、`--wait-online <sec>`。
- **自动 `offscreen` / `host` 模式**：配置了离屏第二用户时默认托管到该用户，否则默认当前用户；可用 `--mode host|offscreen` 显式覆盖。
- **自动目录隔离**：每个 runner 默认使用 `<runnerDir>/_aquarun/{tmp,cache}` 隔离 `TMPDIR` / `RUNNER_TEMP` / `XDG_CACHE_HOME`，不覆盖用户已显式设置的非空值；`--no-isolate-dirs` 可关闭，`clean --work` 仅清理隔离 `tmp`。
- **GUI 串行锁**：`aquarun` 在离屏 Aqua 会话执行命令前按用户加跨进程锁（`<shared_root>/locks/gui-<uid>.lock`，进程崩溃自动释放）；可用 `--no-gui-lock` 或 `AQUARUN_NO_GUI_LOCK=1` 跳过。
- **多离屏用户绑定**：`aquarun config add-user <user> [--ssh-key <path>]` / `remove-user <user>` 维护 `offscreen_users`；`runner up --mode offscreen --user <user>` 只匹配该用户的受管 runner，并在 runner ID 冲突时自动顺延（如 `repo-2`）。
- **Agent 友好**：`plan --json` 全程只读；写操作支持 `--actor agent`，回执包含变更、警告、下一步建议与回滚命令，并写入本地审计流（`history` 可查）。
- **已有 Runner 无损接管**：`discover`/`adopt` 原地接管旧 `actions.runner.*` LaunchAgent，不重新注册、不跨用户 `chown`；`detach` 不执行 `config.sh remove`、不删除 `_work`。
- **轻量可视化看板**：`aquarun runner ui` 仅监听 `127.0.0.1` 并带会话令牌，实时展示状态、日志、旧 plist 冲突、体检建议与 Agent/CLI/UI 审计记录（支持 `--read-only --no-open`）。

## AI Agent 自动识别接入

Skill 与全局规则已经直接内嵌在 `aquarun` 单二进制中（无需 clone 仓库），一条命令即可自动接入本机已安装的 Antigravity / Codex / Claude Code：

```bash
aquarun install-agent
aquarun install-agent --dry-run
```

`aquarun init` 默认会自动执行这一步；接入后 Agent 会在检测到 `aquarun` 时自动离屏跑测，首次初始化可通过 `aquarun init --non-interactive --json` 配合单次 `sudo aquarun init --privileged` 半自动分步完成，重启未重连时通过 `aquarun connect --wait 0` 引导恢复，绝不卡在交互提示或静默退回主屏抢鼠标。

## 安全与使用边界

- 仅建议用于**个人 Apple Silicon 开发机**，不适用于多租户服务器。
- SSH 仅连 `127.0.0.1` 并使用独立密钥；`aquarun init` 开启 `automationmodetool` 免认证开关前会明确征询确认。
- 按 [MIT 许可](LICENSE) 提供。
