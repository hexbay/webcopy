# webcopy

[![Go](https://img.shields.io/badge/Go-1.24-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Release](https://img.shields.io/github/v/release/hexbay/webcopy)](https://github.com/hexbay/webcopy/releases)
[![License](https://img.shields.io/github/license/hexbay/webcopy)](https://github.com/hexbay/webcopy)
[![Stars](https://img.shields.io/github/stars/hexbay/webcopy)](https://github.com/hexbay/webcopy/stargazers)
[![Issues](https://img.shields.io/github/issues/hexbay/webcopy)](https://github.com/hexbay/webcopy/issues)
[![Last Commit](https://img.shields.io/github/last-commit/hexbay/webcopy)](https://github.com/hexbay/webcopy/commits)
[![Go Report Card](https://goreportcard.com/badge/github.com/hexbay/webcopy)](https://goreportcard.com/report/github.com/hexbay/webcopy)

使用 Chrome/Edge（chromedp）渲染页面，并将“首页加载过程中实际请求到的静态资源”打包成可离线部署的 zip。

适用场景：

- **备份/迁移**：将首页及其静态资源打包，便于离线查看或作为部署产物。
- **排查资源缺失**：通过 `--trace` 观察所有请求与响应码。

## 特性

- **真实渲染**：用浏览器渲染，能覆盖 SPA/运行时插入的资源（以实际网络请求为准）。
- **跨域资源打包**：可抓取 CDN/第三方域名资源，并将 HTML 引用重写为本地相对路径。
- **目录结构可控**：默认按原站点路径保存（`--layout=path`），也支持 hash 方式（`--layout=hash`）。
- **调试友好**：支持代理、额外 Header/Cookie、无头/有头模式。

## 快速开始

### 构建

```bash
go build -o webcopy.exe .
```

### 抓取并输出 zip

```bash
webcopy.exe --url https://example.com --out site.zip
```

### 打印所有请求/响应（用于核对抓取是否完整）

```bash
webcopy.exe --url https://example.com --trace --out site.zip
```

## 参数说明

| 参数 | 说明 | 示例 |
|---|---|---|
| `--url` | 目标 URL（必填） | `--url https://example.com` |
| `--out` | 输出 zip 路径 | `--out site.zip` |
| `--timeout` | 总超时（Go Duration） | `--timeout 90s` |
| `--wait` | 最大采集窗口（Go Duration）。到时间后停止等待并继续打包 | `--wait 10s` |
| `--trace` | 打印请求/响应码（含 `Set-Cookie`、body 抓取日志） | `--trace` |
| `--layout` | 资源保存布局：`path`（默认）或 `hash` | `--layout path` |
| `--proxy` | 代理（HTTP/SOCKS5） | `--proxy socks5://127.0.0.1:1080` |
| `--headless` | 是否无头（默认 `true`） | `--headless=false` |
| `--browser` | 指定浏览器可执行文件（可选） | `--browser "C:\\...\\chrome.exe"` |
| `--header` | 追加 Header（可重复） | `--header "User-Agent: ..."` |
| `--cookie` | 注入 Cookie（可重复） | `--cookie "a=b; Domain=example.com; Path=/; HttpOnly"` |

## 常用示例

### 固定时间采集（适用于长连接/轮询导致无法进入 idle）

```bash
webcopy.exe --url https://example.com --wait 5s --out site.zip
```

### 使用代理（HTTP 或 SOCKS5）

```bash
webcopy.exe --url https://example.com --proxy http://127.0.0.1:7890 --out site.zip
```

```bash
webcopy.exe --url https://example.com --proxy socks5://127.0.0.1:1080 --out site.zip
```

### 关闭无头模式（弹出真实浏览器窗口，便于调试/观察验证码等）

```bash
webcopy.exe --url https://example.com --headless=false --out site.zip
```

### 追加 Header / Cookie（常用于登录态/风控）

```bash
webcopy.exe --url https://example.com \
  --header "Authorization: Bearer xxx" \
  --header "User-Agent: Mozilla/5.0" \
  --cookie "sessionid=abc; Domain=example.com; Path=/; Secure; HttpOnly" \
  --out site.zip
```

## 输出结构

zip 中一定会包含 `index.html`，其资源引用会被重写为本地路径。

### `--layout=path`（默认）

- **同域资源**：尽量保持原站点路径，例如：
  - `https://example.com/static/app.css` -> `static/app.css`
- **跨域资源**：保存到 `_ext/<host>/...`，例如：
  - `https://cdn.example.net/a/b.js` -> `_ext/cdn.example.net/a/b.js`

### `--layout=hash`

- `assets/<sha1>.<ext>`

## 说明 / 限制

- 只抓取“首页一次访问过程中浏览器实际加载到的静态资源”，不会递归抓取站内其它页面。
- 默认忽略 XHR/Fetch/WebSocket（接口数据不打包）。
- 对 SPA/懒加载站点：若资源在滚动/交互后才加载，当前不会自动触发滚动。
- 部分站点可能因 CSP、验证码、风控策略等导致抓取不完整。

## 免责声明

请确保你对目标站点的抓取行为符合当地法律法规、网站条款及你的合规要求。

## License

如需开源发布，建议补充 LICENSE 文件（例如 MIT）。
