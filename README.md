# deadseed-rescue

使用**百度网盘**救活无种残片死种的命令行工具（支持 Windows / Linux / NAS）。

提供两种使用方式：
- **模式一（下载做种）**：通过百度网盘秒传或已有的分享链接取回完整文件，校验后补回 qBittorrent 继续做种。
- **模式二（仅分发网盘链接）**：秒传命中后直接生成百度网盘分享链接和提取码，无需自己下载大文件，方便他人用自己的账号或 SVIP 转存下载（支持直接提交到 `https://101.saveanna.ru/`）。

---

## 目录

1. [下载与准备](#1-下载与准备)
2. [登录百度网盘](#2-登录百度网盘)
3. [模式一：下载文件并回写做种](#3-模式一下载文件并回写做种)
4. [模式二：生成并分发百度网盘链接](#4-模式二生成并分发百度网盘链接)
5. [接收别人分享的网盘链接](#5-接收别人分享的网盘链接)
6. [百度网盘离线下载](#6-百度网盘离线下载)
7. [对接 101.saveanna.ru](#7-对接-101saveannaru)
8. [网页操作界面](#8-网页操作界面)
9. [常见问题与错误码](#9-常见问题与错误码)

---

## 1. 下载与准备

前往 [GitHub Releases](https://github.com/louisgoodabxd/deadseed-rescue/releases/latest) 下载对应系统的单文件程序：

- **Windows**：`deadseed-rescue-go.exe`
- **Linux / NAS**：`deadseed-rescue-linux-amd64`（下载后执行 `chmod +x deadseed-rescue-linux-amd64`）

> 无需安装运行环境，解压即用。下面命令以 Windows 为例，Linux 将 `.\deadseed-rescue-go.exe` 替换为 `./deadseed-rescue-linux-amd64` 即可。

---

## 2. 登录百度网盘

1. 在浏览器打开并登录 [百度网盘网页版](https://pan.baidu.com/)。
2. 在程序同目录新建 `baidu_cookie.txt`，填入包含 `BDUSS` 和 `STOKEN` 的 Cookie：
   ```text
   BDUSS=你的BDUSS; STOKEN=你的STOKEN
   ```
   也可以通过环境变量 `BAIDU_BDUSS` 和 `BAIDU_STOKEN` 传入。
3. 验证登录是否有效：
   ```powershell
   .\deadseed-rescue-go.exe login-check --cookie-file baidu_cookie.txt
   ```
   正常会显示你的账号 `uk` 和用户名（不会回显 Cookie）。

> **提示**：请保管好自己的 `baidu_cookie.txt`，不要分享给他人。所有参数（如 `--cookie-file`）都必须写在**子命令后面**。

---

## 3. 模式一：下载文件并回写做种

### 第一步：扫描 qBittorrent 中的可救死种

要求目标文件在本地有**残片且首分片（前 256 KiB）已完整**，且文件名是 32 位 MD5（如 Anna's Archive 种子）；如果是普通文件名，可以用 `--md5-map` 提供映射表。

```powershell
.\deadseed-rescue-go.exe scan `
  --qb-url http://127.0.0.1:8080 `
  --qb-user 用户名 --qb-pass 密码 `
  --output candidates.json
```

常用可选参数：
- `--qb-user` / `--qb-pass`：qBittorrent 开启登录验证时填写（也支持环境变量 `QB_USER` / `QB_PASS`）
- `--hashes`：只扫描指定种子 BTIH（逗号分隔）
- `--md5-map map.json`：普通文件名种子用的外部 MD5 清单（格式 `{"文件名": "32位md5"}`）
- `--min-size`：最小文件字节数，默认 `262144`（256 KiB）；`--max-size`：最大字节数，`0` 不限
- `--workers`：并发数，默认 `8`

### 第二步：先测命中率（可选，不下载）

```powershell
.\deadseed-rescue-go.exe probe `
  --cookie-file baidu_cookie.txt `
  --manifest candidates.json `
  --state state/probe.jsonl `
  --limit 50
```

`--state` 会记录进度，中断后重跑同一条命令自动跳过已完成项。

### 第三步：秒传命中 → 下载 → 校验 → 回写做种

```powershell
.\deadseed-rescue-go.exe rescue `
  --cookie-file baidu_cookie.txt `
  --mode=seed `
  --manifest candidates.json `
  --data-root D:\BTData `
  --torrent-dir C:\qBittorrent\BT_backup `
  --replace --recheck `
  --qb-url http://127.0.0.1:8080 `
  --state state/rescue_seed.jsonl
```

常用可选参数：
- `--data-root`：本地残片根目录（当与 qBittorrent 记录路径不同时填写）
- `--save-dir`：保存到百度网盘的目录，默认 `/deadseed_rescue`
- `--download-dir`：不覆盖原文件时，把下载文件保存到该目录
- `--torrent-dir`：存放 `<BTIH>.torrent` 的目录，用于逐片 SHA1 校验；**默认只有全片校验通过才覆盖原文件**
- `--pcsgo-bin`：可选填入 `BaiduPCS-Go` 路径，大文件下载更稳定
- `--replace`：校验通过后替换原残片文件
- `--recheck`：替换后自动通知 qBittorrent 重新校验做种
- `--delay`：每次请求间隔，默认 `400ms`

### 独立校验种子完整性

```powershell
.\deadseed-rescue-go.exe verify D:\torrents\dead.torrent D:\BTData
```

---

## 4. 模式二：生成并分发百度网盘链接

不想自己下载大文件时，用模式二：秒传命中后直接生成百度网盘分享链接和提取码，导出一份不含任何账号信息的 `.deadseed.json` 清单，也可以顺带提交到 `101.saveanna.ru`。

```powershell
.\deadseed-rescue-go.exe rescue `
  --cookie-file baidu_cookie.txt `
  --mode=share `
  --manifest candidates.json `
  --save-dir /deadseed_rescue `
  --share-manifest out.deadseed.json `
  --share-pwd abcd `
  --submit-site `
  --state state/rescue_share.jsonl
```

- `--share-pwd`：自定义 4 位提取码；不填则随机生成。
- `--submit-site`：自动把分享链接提交到 `101.saveanna.ru`（提交后等待站点审核显示）。

如果文件已经保存在你的百度网盘里，也可以单独生成分享链接：

```powershell
# 从之前的进度文件批量生成（--period: 0=永久, 1/7/30=天数）
.\deadseed-rescue-go.exe export-share --cookie-file baidu_cookie.txt --state state/rescue_share.jsonl --title "AA-pack-1" --period 0 -o pack1.deadseed.json

# 或直接指定网盘文件 fs_id
.\deadseed-rescue-go.exe export-share --cookie-file baidu_cookie.txt --fs-ids 123456,789012 --pwd 9x2k -o pack2.deadseed.json
```

---

## 5. 接收别人分享的网盘链接

用自己的百度网盘账号（或 SVIP 账号）一键转存别人分享的文件，然后按自己的速度下载：

```powershell
# 直接贴分享链接或整段中文分享文案
.\deadseed-rescue-go.exe import-share `
  --cookie-file baidu_cookie.txt `
  --url "链接: https://pan.baidu.com/s/1xxx 提取码: 9x2k" `
  --dest-dir /deadseed_rescue

# 或从 .deadseed.json 清单导入（加 --list-only 可只看列表不转存）
.\deadseed-rescue-go.exe import-share `
  --cookie-file baidu_cookie.txt `
  --manifest pack1.deadseed.json `
  --dest-dir /deadseed_rescue
```

---

## 6. 百度网盘离线下载

```powershell
# 添加磁力 / ed2k / http(s) / 网盘内 .torrent 任务
.\deadseed-rescue-go.exe offline-add --cookie-file baidu_cookie.txt --url "magnet:?xt=urn:btih:..." --save-dir /deadseed_rescue

# 多文件磁力只下载指定编号文件
.\deadseed-rescue-go.exe offline-add --cookie-file baidu_cookie.txt --url "magnet:?xt=urn:btih:..." --selected-idx "1,3"

# 查看任务列表 / 查询进度 / 取消任务
.\deadseed-rescue-go.exe offline-list --cookie-file baidu_cookie.txt
.\deadseed-rescue-go.exe offline-query --cookie-file baidu_cookie.txt --ids 12345,67890
.\deadseed-rescue-go.exe offline-cancel --cookie-file baidu_cookie.txt --id 12345
```

> 说明：离线下载适合**公网还有做种者**或**百度云端已有缓存**的资源；完全无源的死种仍需使用前面的秒传救援。

---

## 7. 对接 101.saveanna.ru

网盘文件统一默认放在百度网盘的 **`/deadseed_rescue`** 目录。该站无需邮箱、邀请码或验证码：

```powershell
# 注册获取站点密钥（可选；匿名也能直接提交，登录便于后续管理自己的分享）
.\deadseed-rescue-go.exe saveanna-register

# 查看死种清单（danger 可选 dead / critical / endangered / all）
.\deadseed-rescue-go.exe saveanna-map --danger dead --limit 20

# 模式一：查询某个种子或书目下已审核通过的百度网盘链接
.\deadseed-rescue-go.exe saveanna-fetch --btih <40位BTIH>
.\deadseed-rescue-go.exe saveanna-fetch --md5 <32位MD5>

# 模式二：提交百度网盘分享链接（提取码会自动填入说明栏）
.\deadseed-rescue-go.exe saveanna-submit --btih <40位BTIH> --share-url "https://pan.baidu.com/s/1xxx" --pwd abcd
.\deadseed-rescue-go.exe saveanna-submit --md5 <32位MD5> --share-url "https://pan.baidu.com/s/1xxx" --pwd abcd --key <可选站点密钥>
```

---

## 8. 网页操作界面

不想记命令时，可以启动网页控制台，然后用浏览器打开 `http://127.0.0.1:18920`：

```powershell
.\deadseed-rescue-go.exe ui `
  --cookie-file baidu_cookie.txt `
  --manifest candidates.json `
  --data-root D:\BTData `
  --save-dir /deadseed_rescue `
  --state state/probe.jsonl `
  --delay 800ms
```

需要从局域网访问时，加上 `--addr 0.0.0.0:18920`。

网页端支持：
- **秒传命中控制台**：启动 / 断点续传 / 停止任务（可调 `limit`、`delay` 与网盘保存目录），实时查看进度条、HIT/MISS/ERROR/SKIP、命中率、入盘容量、涉及种子数、速度与 ETA、错误汇总、记录筛选搜索与运行日志尾，并自动接管已在运行的任务。
- **百度账号与空间状态**：顶部显示当前账号及剩余/总容量。
- **生成分享链接**：从 `state/probe.jsonl` 命中记录导出 `.deadseed.json` 清单或生成百度分享链接，并可一键填入 `101.saveanna.ru` 提交框。
- **101.saveanna.ru 联动**：注册获取站点密钥、查询已通过的百度网盘链接、提交新的分享链接。

---

## 9. 常见问题与错误码

| 错误码 / 现象 | 含义 | 处理办法 |
| :--- | :--- | :--- |
| `-6` / `112` | 登录已过期 | 重新从浏览器获取 `BDUSS` 和 `STOKEN` 更新 `baidu_cookie.txt` |
| `31326` / `31119` | 下载被限流或触发防盗链 | 降低操作频率，或加上 `--pcsgo-bin` 使用 `BaiduPCS-Go` 下载 |
| `31066` | 网盘中找不到该文件 | 确认秒传是否真的命中（`return_type=2`） |
| `115` | 该文件被限制分享 | 跳过该文件，继续处理其他文件 |
| `110` | 达到当天分享数量上限 | 停止分享，24 小时后再试 |
| `-1` | 账号分享功能被禁用 | 立即停止批量分享，更换账号 |
| `36021` / `36023` | 离线下载并发或月次数用完 | 取消旧任务、等下月或使用 SVIP 账号 |
| `36028` | 离线下载找不到资源/死种 | 改用秒传救援模式 |
| `36032` | 离线内容被屏蔽 | 无法通过离线下载获取 |
| qBittorrent 显示文件 `99.x%` | 多文件种子首/尾分片跨进了相邻未完成文件 | 正常现象，只要磁盘 MD5 或内部校验通过，该文件本身已是完整的 |

---

## 声明与许可

- 本工具不内置任何账号、Cookie 或个人数据；导出的 `.deadseed.json` 不含发送方账号信息。
- 请仅用于你有权访问的数据恢复与归档，遵守网盘与站点服务条款。
- 基于 [MIT License](LICENSE) 开源。
