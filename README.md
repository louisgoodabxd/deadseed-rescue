# deadseed-rescue-go

纯 **Go 标准库**重写的死种秒传救援工具（零 CGO、零外部运行依赖、单文件 Windows 二进制），已按真实调研结果原生集成 **`https://101.saveanna.ru/`**（Anna's Seed）。

## 两种运行模式

| 模式 | 命令参数 | 流程 |
| :--- | :--- | :--- |
| **模式一（做种模式）** | `--mode=seed` | 读取 `101.saveanna.ru` 已审核网盘链接（或本地秒传命中） → 转存 / 百度客户端 UI OCR 点击下载 → 逐片 SHA1 校验 → 回写 qBittorrent 触发 `recheck` 做种 |
| **模式二（纯链接分发模式）** | `--mode=share` | 百度 Cookie 秒传命中 → 调用 `pan.baidu.com/share/set` 生成永久分享链接 + 提取码 → 提交到 `101.saveanna.ru`（同时导出 `.deadseed.json`，**无需本人下载大文件**） |

## 101.saveanna.ru 接口与 JS / 网盘位置

经只读探测核实，该站为服务端渲染（无 JWT/OAuth、无验证码）：

- **注册获取密钥**：`POST /account/register`（`next=`）→ `deadseed-rescue-go saveanna-register`
- **登录会话**：`POST /account/`（`key=<密钥>&next=`，存入 CookieJar）
- **核心 JS 位置**：
  - `/js/app.js`（全局库）
  - `/js/seed-map.js`（加载 `/map/data.json`，含 25,386 个种子健康度）
  - `/js/seed-torrent.js`（`/map/torrent/<btih>/` 种子详情与网盘表单）
  - `/js/seed-book-shares.js`（`/md5/<md5>` 动态加载 `/map/book-shares/<md5>`）
- **网盘目录约定**：站点服务端不强制网盘路径，本工具默认使用 **`/deadseed_rescue`**。
- **提交表单规则**：没有独立 `pwd` 字段——提取码写入 `note`（≤500 字），蜜罐字段 `website` **必须留空**；提交后进入管理员审核。

## 常用命令

```powershell
# 查看 101.saveanna.ru JS / 认证路由 / 网盘约定路径
.\deadseed-rescue-go.exe saveanna-assets

# 注册获取站点密钥
.\deadseed-rescue-go.exe saveanna-register

# 拉取并筛选死种地图
.\deadseed-rescue-go.exe saveanna-map --danger dead --limit 20

# 模式一：查询某种子已通过的网盘分享链接
.\deadseed-rescue-go.exe saveanna-fetch --btih <40位BTIH>

# 模式二：向站点提交百度网盘分享链接（提取码自动写入 note）
.\deadseed-rescue-go.exe saveanna-submit --btih <40位BTIH> --share-url "https://pan.baidu.com/s/1xxx" --pwd abcd

# 双模式批量救援（mode=seed 或 mode=share）
.\deadseed-rescue-go.exe --cookie-file baidu_cookie.txt rescue --mode=share --manifest candidates.json --share-manifest out.deadseed.json --submit-site
.\deadseed-rescue-go.exe rescue --mode=seed --manifest candidates.json --ui-download --replace --recheck --torrent-dir BT_backup

# 百度网盘 Windows 客户端 UI OCR 点击取回
.\deadseed-rescue-go.exe ui-download --target <md5或目录名> --wait 300

# 启动内置本地 Web UI（默认 http://127.0.0.1:18920）
.\deadseed-rescue-go.exe ui
```

## 测试与编译

```powershell
go test ./...
go vet ./...
go build -o dist\deadseed-rescue-go.exe .\cmd\deadseed-rescue
```

## 隐私与许可

- 本项目不包含任何硬编码 Cookie、密码、IP、密钥或个人 `uk`。
- 导出的 `.deadseed.json` 不含发送方 `BDUSS`、`STOKEN`、`uk`。
- MIT License。
