# deadseed-rescue-go

[![Release](https://img.shields.io/github/v/release/louisgoodabxd/deadseed-rescue)](https://github.com/louisgoodabxd/deadseed-rescue/releases/latest)
[![Go](https://img.shields.io/badge/Go-1.24%2B-00ADD8?logo=go)](go.mod)
[![License: MIT](https://img.shields.io/badge/License-MIT-green.svg)](LICENSE)

纯 **Go 标准库、纯 API 架构**的死种残片救援与网盘替代分发工具。零 CGO、零外部运行依赖，支持 **Windows / Linux / macOS / NAS 无头环境**单二进制运行，并原生对接 **`https://101.saveanna.ru/`**（Anna's Seed）。

- **已彻底移除**脆性的桌面客户端 UI / OCR 点击自动化，全部能力通过标准 HTTP API 完成。
- **双模式工作流**：既可以取回文件逐片 SHA1 校验后回写做种（`--mode=seed`），也可以不下载大文件、直接把秒传生成的百度网盘分享链接提交分发（`--mode=share`）。
- 特别适合 **Anna's Archive** 等文件名本身就是 32 位 MD5 的死种残片，也支持通过 `--md5-map` 救活普通死种。

---

## 目录

1. [原理解析与实测数据](#1-原理解析与实测数据)
2. [四大网盘横评（为什么选百度）](#2-四大网盘横评为什么选百度)
3. [整体架构与双模式](#3-整体架构与双模式)
4. [安装与凭据配置](#4-安装与凭据配置)
5. [101.saveanna.ru 协议与 JS / 网盘位置](#5-101saveannaru-协议与-js--网盘位置)
6. [完整命令参考（含全部参数）](#6-完整命令参考含全部参数)
7. [内置本地 Web UI 与安全机制](#7-内置本地-web-ui-与安全机制)
8. [常见错误码与排查指南](#8-常见错误码与排查指南)
9. [目录结构、测试与交叉编译](#9-目录结构测试与交叉编译)
10. [隐私、安全声明与开源协议](#10-隐私安全声明与开源协议)

---

## 1. 原理解析与实测数据

### 1.1 为什么纯 `.torrent` 救不了，而“残片 + MD5”可以？

百度网盘秒传接口 `POST https://pan.baidu.com/api/precreate` 经矩阵实验逐项隔离，**硬校验只有以下四项**：

| 字段 | 含义 | 如何满足 |
| :--- | :--- | :--- |
| `size` | 精确文件字节数 | 来自 `.torrent` 或 qBittorrent API |
| `content-md5` | 整文件 MD5（32 位小写 hex） | Anna's Archive 文件名自带，或由 `--md5-map` 提供 |
| `slice-md5` | 文件**前 256 KiB** 的 MD5 | 残片首分片完整即可本地计算 |
| `data_content` | 种子偏移处 **4 KiB 真实字节**（base64） | 偏移由 `md5(uk + content_md5 + data_time)[:8] % (size - 4096 + 1)` 决定；在服务器新鲜窗口（实测约 `[-6h, +1h]`）内本地搜索 `data_time`，使其落进已有残片区间 |

- `block_list`（每 4 MiB 分块 MD5，≥8 GiB 用 16 MiB，≥32 GiB 用 64 MiB）在命中路径上**实测不被服务器硬校验**，填入占位哈希即可通过。
- 命中返回 `errno=0, return_type=2` 并返回云端 `fs_id`，文件瞬间落入自己的网盘。

### 1.2 真实死种实测结果

在真实 Anna's Archive qBittorrent 种子库上的匿名统计与抽样实测：

- 扫描 **3,122** 个无种残片种子 → **114,372** 个未完成文件 → 其中 **8,041 个文件（762 个种子、324.81 GB、缺失 191.73 GB）** 同时满足「MD5 文件名 + 首分片完整」。
- 跨 26 个种子随机/高进度抽样 **30 个文件**执行 `precreate`：
  - **16 HIT / 14 MISS / 0 ERROR = 53.3% 命中率**（高进度组 60.0%、随机组 46.7%）。
- 5 个命中文件实际下载并逐字节校验 MD5 与回传 NAS 做种：
  - **5/5 磁盘 MD5 与文件名 100% 匹配**，全部内部 piece 校验通过（多文件种子中偶见文件进度 `99.x%`，是因为首/尾分片跨进了相邻未完成文件，属正常现象）。

---

## 2. 四大网盘横评（为什么选百度）

| 维度 | **百度网盘**（本项目主力） | **夸克网盘** | **阿里云盘 / Alipan** | **PikPak** |
| :--- | :--- | :--- | :--- | :--- |
| 秒传哈希 | `content-md5` + 首 256KB `slice-md5` + `size` | **整文件 `md5` + `sha1`** + `size` | 首 1KB `pre_hash` + 整文件 `sha1` + `size` | `GCID`（分块 SHA1 的 SHA1） |
| 需真实字节证明？ | 是（4KB，`data_time` 可搜索适配残片） | 公开实现未见 `proof_code`（未实测） | 是（8B，偏移绑定 `access_token`，无时间戳可调） | 公开实现未见（未实测） |
| AA 残片兼容性 | **✅ 可行（已活体闭环）** | ❌ 缺整文件 SHA1 | ❌ 缺整 SHA1 且偏移不可调 | ❌ 上传不行（但磁力 `BTIH` 秒离线可试） |
| BT/磁力离线 API | ✅ `services/cloud_dl`（已集成） | ❌ 无公开 Web 离线 API | ❌ 审核严且无稳定第三方离线 API | ✅ 原生主打（审核最宽松） |
| 第三方/API 限速 | 免费强限速；SVIP 满速 | 免费限速；挂载亦受限 | 未买三方权益包限 0.5–1.5 MB/s | 免费 6GB/限次；VIP 10TB 满速 |

> **结论**：百度网盘是目前唯一同时满足「MD5 文件名 + 首 256KB 残片 + 可搜索时间偏移证明」的云盘；PikPak 仅适合未来作为纯磁力 `BTIH` 秒离线的补充通道。

---

## 3. 整体架构与双模式

```mermaid
flowchart LR
    QB["qBittorrent WebUI API"] -->|scan| M["candidates.json"]
    M -->|rescue| P["Baidu /api/precreate<br/>(HIT return_type=2)"]
    P -->|"--mode=seed<br/>(做种模式)"| DL["dlink / BaiduPCS-Go 下载"]
    DL --> V["流式逐片 SHA1 校验<br/>(torrent.InspectOwnedSpans)"]
    V -->|"全通过才替换"| R["回写原残片 + qB recheck"]
    P -->|"--mode=share<br/>(纯分发模式)"| SH["POST /share/set<br/>(bdstoken + 永久/限时)"]
    SH --> J[".deadseed.json 清单"]
    SH --> SA["POST 101.saveanna.ru<br/>(提取码写入 note)"]
    SA -->|"接收方使用自有/SVIP账号"| IMP["import-share 转存 + 下载 + verify"]
```

| 模式 | 参数 | 适用场景 | 特点 |
| :--- | :--- | :--- | :--- |
| **模式一（做种模式）** | `--mode=seed` | 自己有 SVIP 或愿意下载补回 NAS | 秒传命中 → 下载 → 流式 SHA1 验真 → 原子替换原残片（跨卷自动回退 copy+remove）→ 触发 qB `recheck` |
| **模式二（纯链接分发）** | `--mode=share` | **不想受限于自己账号的下载速度** | 秒传命中 → 直接生成百度分享链接 + 提取码 → 可选提交 `101.saveanna.ru` 并导出 `.deadseed.json`；**全程无需本人下载文件**，接收方用自己或 SVIP 账号转存下载 |

---

## 4. 安装与凭据配置

### 4.1 下载预编译二进制（推荐）

前往 [GitHub Releases](https://github.com/louisgoodabxd/deadseed-rescue/releases/latest) 下载：

- **Windows amd64**：`deadseed-rescue-go.exe`
- **Linux amd64**（NAS / 服务器）：`deadseed-rescue-linux-amd64`（下载后 `chmod +x deadseed-rescue-linux-amd64`）

### 4.2 从源码编译

需要 Go 1.24+（零第三方依赖）：

```bash
git clone https://github.com/louisgoodabxd/deadseed-rescue.git
cd deadseed-rescue
go build -ldflags "-s -w" -o dist/deadseed-rescue-go.exe ./cmd/deadseed-rescue
```

### 4.3 凭据与环境变量

**切勿将任何真实 Cookie、密钥或密码提交到 Git 仓库。**

| 变量 / 文件 | 用途 | 备注 |
| :--- | :--- | :--- |
| `BAIDU_BDUSS` / `BAIDU_STOKEN` | 百度网盘登录态 | 优先于 `--cookie-file` 读取；缺少 `STOKEN` 可能导致转存/分享失败 |
| `--cookie-file baidu_cookie.txt` | 百度 Cookie 文件 | 内容格式：`BDUSS=xxx; STOKEN=yyy`（也支持粘贴完整 `Cookie:` 请求头） |
| `QB_USER` / `QB_PASS` | qBittorrent WebUI 登录 | 本地开启 `LocalHostAuth=false` 时可留空 |
| `SAVEANNA_KEY` | `101.saveanna.ru` 密钥 | 可选；不登录也能匿名提交，登录后可在 `/map/my-shares` 管理 |

> **重要参数顺序**：所有子命令 flag（包括 `--cookie-file`）**必须放在子命令之后**，例如：
> `deadseed-rescue-go.exe rescue --cookie-file baidu_cookie.txt ...`
> 放在子命令之前会被当作命令名报错。

---

## 5. 101.saveanna.ru 协议与 JS / 网盘位置

以下路径基于对 `https://101.saveanna.ru/` 的只读探测核实（无 CAPTCHA / 无 JWT / 无 OAuth，服务端渲染 HTML + vanilla JS）：

| 用途 | 路径 / 方法 | 关键说明 |
| :--- | :--- | :--- |
| **注册获取密钥** | `POST /account/register` | 表单 `next=`；返回页面含不透明密钥（`key`）与 Session Cookie |
| **登录会话** | `POST /account/` | 表单 `key=<密钥>&next=`，存入 CookieJar（仅管理 `/map/my-shares` 或 `/issue` 批量上传需要） |
| **种子地图数据** | `GET /map/data.json` | 约 11 MB JSON（缓存 300s），包含 25,386 个种子健康度（`dead` / `critical` / `endangered` / `healthy`） |
| **种子级查询 / 提交** | `GET/POST /map/torrent/<btih>/` | 表单 A：字段 `share_url`、`note`、`email`、`use_alias`、`alias`、`website` |
| **书籍级查询 / 提交** | `GET/POST /map/book-shares/<md5>` | 表单 B：在表单 A 基础上附带 `btihs` / `btih` |
| **核心 JS 位置** | `/js/app.js`、`/js/seed-map.js`、`/js/seed-torrent.js`、`/js/seed-book-shares.js` | `seed-map.js` 消费 `/map/data.json`；`seed-torrent.js` 管理种子表单；`seed-book-shares.js` 异步拉取书目分享片段 |
| **网盘目录约定** | `/deadseed_rescue` | 站点不强制目录名，本工具默认统一存入 `/deadseed_rescue` |

**表单重要规则**：
- **没有独立的 `pwd` 字段**：提取码必须写进 `note`（最多 500 字符；`saveanna-submit` 会自动格式化 `提取码：xxxx\nBTIH: ...\n文件: ...\n网盘目录: ...`）。
- **蜜罐字段 `website` 必须留空**（本工具已强制写死 `website=""`）。
- 提交后进入管理员审核（`pending`），审核通过后才在公开页 `#share-links` 显示。

---

## 6. 完整命令参考（含全部参数）

查看内建帮助：`.\deadseed-rescue-go.exe --help`（Linux 用 `./deadseed-rescue-linux-amd64`）。

### 6.1 百度登录态检查：`login-check`

只输出 `uk`、`uname` 与是否包含 `STOKEN`，**绝不回显 Cookie 明文**。

```powershell
.\deadseed-rescue-go.exe login-check --cookie-file baidu_cookie.txt
```

### 6.2 扫描 qBittorrent 无种残片：`scan`

```powershell
.\deadseed-rescue-go.exe scan `
  --qb-url http://127.0.0.1:8080 `
  --qb-user admin --qb-pass secret `
  --workers 8 `
  --output candidates.json
```

| 参数 | 默认值 | 说明 |
| :--- | :--- | :--- |
| `--qb-url` | `http://127.0.0.1:8080` | qBittorrent WebUI 地址 |
| `--qb-user` / `--qb-pass` | `QB_USER` / `QB_PASS` | WebUI 登录凭据 |
| `--hashes` | 空 | 逗号分隔的 BTIH，只扫描指定种子 |
| `--md5-map` | 空 | 可选外部 JSON 映射（`{"相对路径或文件名": "32位md5"}`），用于非 MD5 文件名种子 |
| `--workers` | `8` | 并发 API 扫描协程数 |
| `--min-size` | `262144` (256 KiB) | 最小文件字节数（传负数可关闭下限；`0` 保持默认 256 KiB） |
| `--max-size` | `0` | 最大文件字节数（`0` 不限） |
| `--allow-missing-first-piece` | `false` | 允许首分片不完整的文件进入清单（一般保持默认） |
| `--output` | 空 | 将汇总与候选列表写入 JSON 清单 |

### 6.3 命中率探测：`probe`

只执行 `precreate` 检测，不下载文件；配合 `--state` 支持 JSONL 断点续跑。

```powershell
.\deadseed-rescue-go.exe probe `
  --cookie-file baidu_cookie.txt `
  --manifest candidates.json `
  --state state/probe.jsonl `
  --limit 50 `
  --delay 400ms
```

### 6.4 双模式救援：`rescue`

**模式一（下载 + SHA1 验真 + 回写做种）**：

```powershell
.\deadseed-rescue-go.exe rescue `
  --cookie-file baidu_cookie.txt `
  --mode=seed `
  --manifest candidates.json `
  --data-root D:\BTData `
  --torrent-dir C:\qBittorrent\BT_backup `
  --pcsgo-bin C:\tools\BaiduPCS-Go.exe `
  --replace --recheck `
  --qb-url http://127.0.0.1:8080 `
  --state state/rescue_seed.jsonl
```

**模式二（秒传命中 → 生成分享链接 → 导出 `.deadseed.json` → 提交 `101.saveanna.ru`）**：

```powershell
.\deadseed-rescue-go.exe rescue `
  --cookie-file baidu_cookie.txt `
  --mode=share `
  --manifest candidates.json `
  --save-dir /deadseed_rescue `
  --share-manifest out.deadseed.json `
  --share-pwd abcd `
  --submit-site `
  --site-url https://101.saveanna.ru `
  --state state/rescue_share.jsonl
```

| 参数 | 默认值 | 说明 |
| :--- | :--- | :--- |
| `--mode` | `seed` | `seed`（下载校验做种）或 `share`（纯分享链接分发） |
| `--manifest` | 必填 | `scan` 生成的候选清单 |
| `--data-root` | 空 | 覆盖清单内记录的 `save_path`（远程挂载/迁移目录时使用） |
| `--save-dir` | `/deadseed_rescue` | 百度网盘目标目录 |
| `--download-dir` | 空 | 非 `--replace` 时的本地下载输出目录 |
| `--torrent-dir` | 空 | 存放 `<hash>.torrent` 的目录，用于逐片 SHA1 验真 |
| `--pcsgo-bin` | 空 | 可选 `BaiduPCS-Go` 路径（大文件更稳定）；留空则走 `dlink` 直连 |
| `--replace` | `false` | 校验全过后原子替换原残片（跨卷自动回退 copy+remove） |
| `--allow-unverified` | `false` | **不安全**：仅在明确知晓风险时放行未做 SHA1 校验的 `--replace` |
| `--recheck` | `false` | 替换后调用 qBittorrent `/api/v2/torrents/recheck` |
| `--state` | 空 | JSONL 断点续跑日志路径（跳过已完成 `HIT`/`MISS`/`RESCUED`） |
| `--limit` / `--delay` | `0` / `400ms` | 限制处理数量 / 两次 `precreate` 间隔 |
| `--share-manifest` | 空 | `mode=share`：导出的 `.deadseed.json` 路径（不含 Cookie / `uk`） |
| `--share-pwd` | 空 | `mode=share`：4 位提取码（留空自动随机生成） |
| `--submit-site` | `false` | `mode=share`：将生成的分享链接自动提交到 SaveAnna |
| `--site-url` / `--site-key` | `https://101.saveanna.ru` / `SAVEANNA_KEY` | 目标站点地址与可选密钥 |

### 6.5 百度离线下载 API：`offline-add` / `offline-list` / `offline-query` / `offline-cancel`

```powershell
# 提交磁力 / ed2k / http(s) / 云端 .torrent 路径（--type 0 自动识别）
.\deadseed-rescue-go.exe offline-add --cookie-file baidu_cookie.txt --url "magnet:?xt=urn:btih:..." --save-dir /deadseed_rescue

# 多文件磁力只下载指定索引
.\deadseed-rescue-go.exe offline-add --cookie-file baidu_cookie.txt --url "magnet:?xt=urn:btih:..." --selected-idx "1,3"

# 查询列表 / 状态 / 取消任务
.\deadseed-rescue-go.exe offline-list --cookie-file baidu_cookie.txt
.\deadseed-rescue-go.exe offline-query --cookie-file baidu_cookie.txt --ids 12345,67890
.\deadseed-rescue-go.exe offline-cancel --cookie-file baidu_cookie.txt --id 12345
```

> 提醒：离线下载仅对**公网有源**或**百度云端已有缓存**的资源有效；真正 0 做种无缓存死种会报 `36028`，无法替代 `precreate` 秒传。

### 6.6 分享导出与接收转存：`export-share` / `import-share`

```powershell
# 发布端：从断点日志或指定 fs_id 创建分享链接并导出便携清单
.\deadseed-rescue-go.exe export-share --cookie-file baidu_cookie.txt --state state/rescue_share.jsonl --title "AA-pack-1" --period 0 -o pack1.deadseed.json
.\deadseed-rescue-go.exe export-share --cookie-file baidu_cookie.txt --fs-ids 123456,789012 --pwd 9x2k --output pack2.deadseed.json

# 仅生成清单不调用百度分享 API
.\deadseed-rescue-go.exe export-share --state state/rescue_share.jsonl --no-share-api -o pack1.deadseed.json

# 接收端：从分享链接（支持中文论坛整段文案）或 .deadseed.json 一键转存到自己网盘
.\deadseed-rescue-go.exe import-share --cookie-file baidu_cookie.txt --url "链接: https://pan.baidu.com/s/1xxx 提取码: 9x2k" --dest-dir /deadseed_rescue
.\deadseed-rescue-go.exe import-share --cookie-file baidu_cookie.txt --manifest pack1.deadseed.json --list-only
```

- `--period`：`0` = 永久，`1` / `7` / `30` = 对应天数。

### 6.7 独立种子校验：`verify`

流式读取并逐片核验 SHA1（恒定内存，支持数十 GB 种子）：

```powershell
.\deadseed-rescue-go.exe verify D:\torrents\dead.torrent D:\BTData
```

### 6.8 `101.saveanna.ru` 联动命令

```powershell
# 1. 查看站点 JS 模块、认证路由与默认网盘目录约定
.\deadseed-rescue-go.exe saveanna-assets

# 2. 注册获取站点密钥（POST /account/register）
.\deadseed-rescue-go.exe saveanna-register

# 3. 拉取并筛选死种地图（dead | critical | endangered | all）
.\deadseed-rescue-go.exe saveanna-map --danger dead --limit 20 --output dead_map.json

# 4. 模式一：查询某个种子或书目下已审核通过的网盘链接
.\deadseed-rescue-go.exe saveanna-fetch --btih <40位BTIH>
.\deadseed-rescue-go.exe saveanna-fetch --md5 <32位MD5>

# 5. 模式二：提交百度分享链接到种子页或书目页（提取码自动写入 note，蜜罐 website 留空）
.\deadseed-rescue-go.exe saveanna-submit --btih <40位BTIH> --share-url "https://pan.baidu.com/s/1xxx" --pwd abcd --pan-dir /deadseed_rescue
.\deadseed-rescue-go.exe saveanna-submit --md5 <32位MD5> --share-url "https://pan.baidu.com/s/1xxx" --pwd abcd --key <可选站点密钥>
```

---

## 7. 内置本地 Web UI 与安全机制

启动内置单页控制面板（无外部依赖，默认仅监听回环地址）：

```powershell
.\deadseed-rescue-go.exe ui --addr 127.0.0.1:18920 --allowed-site https://101.saveanna.ru
```

支持：查看 JS/接口位置、注册获取站点密钥、**模式一/模式二切换**、按 `BTIH` 查询已审核链接或提交新分享链接。

`v0.3.1-go` 内置安全加固：
- **防未校验覆盖**：`--replace` 默认必须经过 `InspectOwnedSpans` 全片 SHA1 校验通过，否则拒绝覆盖原文件。
- **防路径穿越**：`SafeJoin`（基于 `filepath.Rel` 严格边界检查）+ 32/40 位 hex 校验，阻断恶意 `.torrent` / 清单里的 `..` 与绝对路径。
- **WebUI 防护**：每次启动随机生成 32 字节 `X-CSRF-Token`、强制 `Content-Type: application/json` 与同源 `Origin` 校验、`/api/saveanna/fetch` 仅允许 POST、`site_url` 仅放行 `--allowed-site` 白名单内 HTTPS 主机（拒绝回环/私网 SSRF）；绑定非回环 `--addr` 时打印安全警告。
- **凭证保护**：`dlink` 跨域重定向显式剥离 `Cookie`；`.deadseed.json` 不包含 `BDUSS` / `STOKEN` / `uk`；`RequestJSON` 启用 `UseNumber()` 防止 64 位 `fs_id` / `share_id` / `uk` 经 `float64` 丢精度。

---

## 8. 常见错误码与排查指南

| 来源 | 错误码 | 含义 | 建议处理 |
| :--- | :--- | :--- | :--- |
| 百度通用 | `-6` / `112` | 登录态或 `bdstoken` 失效 | 重新获取 `BDUSS` + `STOKEN` 写入 `baidu_cookie.txt` |
| `dlink` | `31326` / `31119` | 防盗链 / 未授权 / UA 或 IP 风控 | 检查 `User-Agent: pan.baidu.com`、降低并发，或改用 `--pcsgo-bin` |
| `dlink` | `31066` | 云端文件不存在 | 确认 `precreate` 是否确实 `return_type=2` 命中 |
| `share/set` | `115` | 单文件违规/版权禁止分享 | 工具自动识别（`IsBannedFile`），跳过该文件继续其余任务 |
| `share/set` | `110` | 达到当日分享上限 | 工具返回非零退出（`IsDailyLimit`），24 小时后重试 |
| `share/set` | `-1` | 账号分享功能被禁用 | 立即停止批量分享，更换账号 |
| `cloud_dl` | `36021` / `36023` | 普通账号并发/月离线配额上限 | 取消旧任务或等待下月/升级 SVIP |
| `cloud_dl` | `36028` | 无源 / 死种（云端找不到 Peer/缓存） | 改走 `precreate` 残片秒传 |
| `cloud_dl` | `36032` | 违规内容被屏蔽 | 无法通过离线下载获取 |
| qBittorrent | 文件显示 `99.x%` | 多文件种子首/尾分片跨界 | 属于正常现象：用 `verify` 或查看磁盘 `md5sum`，只要内部片全过且 MD5 匹配即代表文件本身 100% 完整 |

---

## 9. 目录结构、测试与交叉编译

```text
deadseed-rescue-go/
├── cmd/deadseed-rescue/main.go    # CLI 入口、双模式救援、内置 Web UI
├── internal/
│   ├── baidu/                     # precreate 秒传、getinfo、bdstoken、dlink / PCS-Go 下载
│   ├── clouddl/                   # services/cloud_dl 离线下载 API
│   ├── qbittorrent/               # WebUI API v2（兼容 v5 /start -> /resume）
│   ├── saveanna/                  # 101.saveanna.ru 注册/登录/地图/查询/提交客户端
│   ├── scanner/                   # 并发扫描无种残片 + piece_range 校验 + 去重
│   ├── share/                     # share/set/verify/list/transfer + .deadseed.json 清单
│   ├── site/                      # 可配置通用站点适配器（供非 SaveAnna 站点复用）
│   └── torrent/                   # bencode、流式 SHA1 校验、SafeJoin 防穿越
├── go.mod
├── .gitignore
├── LICENSE
└── README.md
```

运行静态检查与全量无缓存测试：

```powershell
go vet ./...
go test -count=1 ./...
```

交叉编译 Windows + Linux 双端单二进制：

```powershell
$env:GOOS="windows"; $env:GOARCH="amd64"; go build -ldflags "-s -w" -o dist\deadseed-rescue-go.exe .\cmd\deadseed-rescue
$env:GOOS="linux";   $env:GOARCH="amd64"; go build -ldflags "-s -w" -o dist\deadseed-rescue-linux-amd64 .\cmd\deadseed-rescue
Remove-Item Env:GOOS,Env:GOARCH
```

---

## 10. 隐私、安全声明与开源协议

- 本仓库及 Release 二进制不包含任何硬编码账号、密码、Cookie、站点密钥、私有 IP 或个人 `uk`。
- `.gitignore` 已默认排除 `baidu_cookie.txt`、`*cookie*.txt`、`bduss*.txt`、`stoken*.txt`、`*.deadseed.json`、`manifest*.json`、`config*.json`、`candidates*.json`、`results*.json`、`*.jsonl`、`*.part`、`dist/`。
- 请仅用于你拥有合法访问权限的数据恢复与归档校验，并遵守相关服务条款与当地法律法规。
- 批量调用建议保留 `--delay`（默认 `400ms`），访问 `101.saveanna.ru` 时尊重其 `robots.txt` 的 `Crawl-delay: 10`。
- 本项目基于 [MIT License](LICENSE) 开源。
