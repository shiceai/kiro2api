<h1 align="center">KIRO2API</h1>

<p align="center"><strong>把 Kiro 账号池变成可调度、可观测的 Anthropic 兼容 API 网关</strong></p>

<p align="center">简体中文 | <a href="README_EN.md">English</a></p>

> **开发中，还不能使用。** 代码从 [agy2api](https://github.com/shiceai/agy2api)（Antigravity 账号池网关）起步，
> 正在把上游换成 Kiro；换完之前程序的行为仍是 agy2api 的，`docs/` 里的说明也还没改。

目标：管理多个 Kiro 账号（先支持 Kiro API Key），负责选号、冷却恢复、失败换号和额度避让，对外提供 Anthropic Messages
接口（Claude Code 等可直接接入），自带管理端。

> **风险提示**：本项目经 Kiro 账号访问 AWS 的 Kiro / Amazon Q 接口，这种用法可能违反 Kiro 的服务条款，
> 账号可能被限制或封禁。仅供学习和技术研究，风险自负。

## 开发

```bash
# 完整检查（gofmt、go vet、staticcheck、go test、前端类型检查）
bash scripts/check.sh

# 构建（前端 + 后端，输出 bin/kiro2api）
bash scripts/build.sh
```

默认监听 `127.0.0.1:8250`，环境变量前缀 `KIRO2API_`。

## 许可证

[MIT](LICENSE)
