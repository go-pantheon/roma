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

DevNorm 命令见 `.devnorm/config.json`。可选的 `.githooks/pre-commit` 只检查暂存快照，执行 `format`。先检查 `git config --get core.hooksPath` 和现有钩子，确认没有冲突后可用 `git config --local core.hooksPath .githooks` 启用。
