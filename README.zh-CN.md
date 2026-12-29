# aquarun

[English](README.md)

`aquarun` 用于在 Apple Silicon Mac 上将原生 macOS 图形界面测试、UI 自动化套件与真机 GPU 任务隔离投递到本机第二用户的离屏虚拟桌面执行——不干扰主屏鼠标、键盘焦点、输入法与窗口，且不修改目标 Git 仓库——并用同一个零依赖静态二进制管理本机 macOS GitHub 自托管 Runner。

## 使用 AI 编码 Agent 接入

把本仓库地址发给本机 AI 编码 Agent（Antigravity、Codex、Claude Code 或其他支持技能文件的 Agent），用自然语言说明目标即可，例如在本机安装 `aquarun` 或管理本地 GitHub Runner。

> **Agent 操作指南**：完整步骤见 [skills/aquarun/SKILL.md](skills/aquarun/SKILL.md)，常驻规则见 [rules/aquarun.md](rules/aquarun.md)；尚未安装二进制时先执行 [install.sh](install.sh)。

### 核心亮点

- **一句话冷启动安装与初始化**：Agent 自动下载校验二进制、为本机已检测到的 Agent 写入内嵌技能与规则，并在不提权、不阻塞的前提下生成回环 SSH 密钥与配置；随后按依赖顺序分步引导剩余 macOS 安全确认（一次终端提权配置、系统共享开关、首次离屏桌面登录），每步自动复检并端到端校验 Metal GPU。
- **离屏隔离与失败保护**：原生 GUI、XCUITest 与 Metal 界面测试自动投递离屏执行，纯无头测试直接运行；当离屏桌面已配置但离线时，拒绝静默退回主屏抢占焦点。
- **先预演再变更的 Runner 管理**：改动本机前先只读盘点并给出方案（离屏/宿主机模式、隔离目录、纳管或全新安装、按机型自定义名称、绝不在聊天索要 PAT 的鉴权方式与回滚路径），确认后部署至远端在线，并可随时打开仅限本机访问的可视化看板查看实时状态与脱敏审计流。
- **零运行时依赖与零仓库污染**：纯 Go 标准库构建的独立静态 macOS 二进制，远程下载强制密码学校验，无需向业务仓库提交宿主机凭据或包装脚本。

## 使用边界

- **适用机器**：面向个人 Apple Silicon 开发机与单主控 macOS 构建机，不适用于多租户服务器。
- **系统安全交互点**：提权、系统共享开关与首次虚拟桌面登录由 macOS 限制静默自动化，始终保留为显式用户操作。
- **可见权衡**：UI 自动化运行期间受系统完整性保护的半透明提示条仍会显示（键鼠、焦点与窗口保持隔离）；重型 GPU 任务仍与主桌面共享统一内存与算力带宽。

## 具体参考

遵循本仓库「文档与代码零信息交集」维护标准，具体命令参数、默认值、文件路径、网络绑定与部署契约仅保存在可执行产物与结构化清单中：

- **Agent 操作指南与常驻规则**：[skills/aquarun/SKILL.md](skills/aquarun/SKILL.md) · [rules/aquarun.md](rules/aquarun.md)
- **安装脚本与 CI Composite Action**：[install.sh](install.sh) · [action.yml](action.yml)
- **百年维护宪章与架构契约**：[MAINTENANCE.md](MAINTENANCE.md) · `architecture/`
- **具体命令行用法与默认值**：直接执行二进制内置帮助或阅读源码。
- **开源许可**：[MIT](LICENSE)
