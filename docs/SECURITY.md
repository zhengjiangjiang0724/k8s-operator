# 依赖漏洞与 govulncheck

本文记录当前仓库的 Go 依赖漏洞扫描策略，以及为清除既有可达 CVE 所做的升级。

## 扫描方式

CI 使用固定版本：

```bash
go install golang.org/x/vuln/cmd/govulncheck@v1.7.0
govulncheck ./...
```

默认按调用图报告**可达**漏洞。发现可达 CVE 时，`govulncheck` 以退出码 3 失败，`.github/workflows/security.yml` 会阻断合并。Trivy 文件系统扫描和镜像扫描仍为信息性检查。

本地复查：

```bash
govulncheck ./...
govulncheck -show verbose ./...
```

## 为何升级到 Go 1.26.12

原先 `go.mod` 为 `go 1.25.10`，升至 `go 1.26.12` 有两个独立原因：

1. **依赖模块最低 Go 版本要求**：清除可达 CVE 所需的最低修复版本中，以下模块声明了 `go 1.26.0`：

| 模块 | 修复版本 | 该版本 `go` 指令 |
|---|---|---|
| `golang.org/x/net` | `v0.64.0` | `go 1.26.0` |
| `go.opentelemetry.io/otel/sdk` | `v1.47.0` | `go 1.26.0` |
| `go.opentelemetry.io/otel/trace` | `v1.47.0` | `go 1.26.0` |

Go 1.21 起，主模块的 `go` 指令必须不低于依赖模块。

2. **Go 1.25.10 标准库自身的可达 CVE**：使用 CI 原先的工具链 `GOTOOLCHAIN=go1.25.10` 复现扫描时，除 14 条传递依赖模块漏洞外，还存在 20 条仅属于 Go 1.25.10 标准库的可达漏洞（合计 34 条），其中多条（如 `GO-2026-7052`、`GO-2026-7051`、`GO-2026-7049`、`GO-2026-7039`、`GO-2026-7037`）仅在 `go1.26.12` 中修复，无 Go 1.25 补丁。

因此本次取当时最新的 1.26 补丁版 `1.26.12`，同步更新 `Dockerfile` 与 `.devcontainer/devcontainer.json`，并在 `.golangci.yml` 中关闭 Go 1.26 触发的 `modernize/newexpr` 以保持 Kubernetes 惯用的 `ptr.To(...)` 写法。

`golang.org/x/text`（`v0.39.0`）与 `google.golang.org/grpc`（`v1.83.1`）的最低修复版本仍支持 Go 1.25，但完整清除所有可达 CVE 仍需升级到 Go 1.26.12。

## 升级前后

扫描器：`govulncheck@v1.7.0`。数据库日期：2026-12-16（`2026-12-16 21:59:06 +0000 UTC`）。

### 升级前

- 在 CI 原工具链 `GOTOOLCHAIN=go1.25.10` 下扫描：共 **34 条可达漏洞**（14 条涉及以下 5 组传递依赖模块 + 20 条仅影响 Go 1.25.10 标准库），另有 9 条“已导入但未调用”和 13 条“仅模块依赖”发现。
- 仅统计传递依赖模块（14 条可达）：

| ID | 模块 | 发现版本 | 修复版本 |
|---|---|---|---|
| GO-2026-7052 | `golang.org/x/net` | v0.53.0 | v0.64.0 |
| GO-2026-7051 | `golang.org/x/net` | v0.53.0 | v0.64.0 |
| GO-2026-6974 | `go.opentelemetry.io/otel/sdk`、`trace` | v1.40.0 | v1.47.0 |
| GO-2026-6617 | `golang.org/x/net` | v0.53.0 | v0.60.0 |
| GO-2026-6612 | `golang.org/x/net` | v0.53.0 | v0.60.0 |
| GO-2026-6611 | `golang.org/x/net` | v0.53.0 | v0.60.0 |
| GO-2026-6610 | `golang.org/x/net` | v0.53.0 | v0.60.0 |
| GO-2026-6603 | `golang.org/x/net` | v0.53.0 | v0.60.0 |
| GO-2026-6505 | `otlptrace`、`otlptracegrpc`、`otel/sdk` | v1.34.0 / v1.40.0 | v1.45.0 |
| GO-2026-6348 | `google.golang.org/grpc` | v1.72.2 | v1.83.1 |
| GO-2026-6061 | `google.golang.org/grpc` | v1.72.2 | v1.82.1 |
| GO-2026-5970 | `golang.org/x/text` | v0.36.0 | v0.39.0 |
| GO-2026-5506 | `go.opentelemetry.io/otel` | v1.40.0 | v1.41.0 |
| GO-2026-5026 | `golang.org/x/net` | v0.53.0 | v0.57.0 |

### 升级后

直接相关模块升至：

- `golang.org/x/net` `v0.53.0` → `v0.65.0`
- `golang.org/x/text` `v0.36.0` → `v0.45.0`
- `go.opentelemetry.io/otel` 及相关模块 → `v1.48.0`
- `google.golang.org/grpc` `v1.72.2` → `v1.86.0`
- `github.com/google/cel-go` `v0.26.0` → `v0.30.0`（清除最后一条已导入但未调用的 GO-2026-6094）

在 `GOTOOLCHAIN=go1.26.12` 与本机 `go1.27.5` 下运行 `govulncheck ./...` 与 `govulncheck -show verbose ./...` 均为：

```text
No vulnerabilities found.
```

可达、已导入未调用、仅模块依赖三类结果均为 0（退出码 0）。因此恢复严格门禁：发现即失败，不再把退出码 3 降级为 warning。
