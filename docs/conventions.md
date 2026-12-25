# roma 检查说明

在仓库根目录使用 Python 3 运行以下命令。

```sh
python3 -B tools/check.py quick
python3 -B tools/check.py full
```

使用 Go 1.27.5。先准备好本地模块缓存。完整检查还需要 golangci-lint v2.16.0 和支持竞态检测的 C 编译器。可用 `GOLANGCI_LINT_BIN` 指定可执行文件。

- `format` 用 `gofmt -l` 列出格式问题，不改写文件。
- `quick` 在格式检查后运行 `go vet ./...`。
- `full` 继续运行 golangci-lint 和 `go test -race -count=1 ./...`。
- 按需运行 `python3 -B tools/check.py vuln`。需准备 govulncheck v1.9.0 或设置 `GOVULNCHECK_BIN`，默认会访问漏洞数据库。

除格式检查外，Go 命令在临时副本中执行。本地检查关闭模块下载。新增代码要处理返回的错误，为并发任务定义退出条件，并在对应包内覆盖边界行为。

在已具备 `go.work` 和三个 `deps/fabrica-*` 模块的服务仓运行。检查独立归档时可将 `GOWORK` 设为原服务仓 `go.work` 的绝对路径。检查会核对工作区路径，再按已提交的 `go.mod` 本地替换构建，避免依赖开发机的 `go.work.sum`。

## 提交和 CI

使用支持配置钩子的 Git 2.56 或更新版本，准备 Bun 1.3.11、DevNorm 2.0.1、Gitleaks 8.30.1 和 Commitizen 4.21.1。Go 模块另需 go-licenses v2.0.1。各仓单独安装，子模块也需在自己的根目录安装。先运行 `dn audit` 核对已有钩子。如果之前安装过本项目的 pre-commit 框架，可用 `pre-commit uninstall -t pre-commit` 卸载。遇到其他自定义钩子时先确认用途。

```sh
python3 -B tools/quality.py install
dn audit
```

安装仅写入本仓本地配置及钩子。移动工具目录或重新克隆后需重装。提交前检查暂存快照、空白、文本末尾换行和敏感信息，提交消息由 Commitizen 校验。推送前运行 DevNorm 推送门。修改 go.mod、go.sum 或依赖指针时还会检查依赖许可证。工具或依赖缺失会中止检查。IDE 启动 Git 时也应继承命令行工具的 PATH，供 DevNorm 独立钩子使用。

CI 对所有推送和 PR 运行。以 HEAD 和 PR 目标提交或推送前提交的共同祖先为基线，运行 `dn guard tests`、`dn gate integrate` 和区间检查。可在干净工作区用 `python3 -B tools/quality.py ci main` 重放区间检查。独立归档检查请将 GOWORK 设为本仓 go.work 的绝对路径。
