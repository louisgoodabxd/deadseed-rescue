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

> 无需安装运行环境，解压即用。**Windows 直接双击 `deadseed-rescue-go.exe` 即可打开终端并自动弹出网页控制台**——保持终端窗口打开即表示软件正在运行，关闭终端或按 `Ctrl+C` 即可退出（若端口 `18920` 被占用会自动顺延）。命令行用法如下，Linux 将 `.\deadseed-rescue-go.exe` 替换为 `./deadseed-rescue-linux-amd64` 即可。

---

## 2. 登录百度网盘

### 方式一：网页向导自动登录（桌面端推荐）

直接启动网页界面并访问 `http://127.0.0.1:18920`：

```powershell
.\deadseed-rescue-go.exe ui
```

首次运行会自动打开**「设置向导」第 1 步**，点击 **「自动打开 Edge / Chrome 登录百度网盘」**：
- 会弹出一个**完全独立**的临时浏览器窗口打开 `https://pan.baidu.com/`（不影响你的日常浏览器数据）。
- 在窗口里使用扫码、短信或密码完成登录，程序会自动提取 `.baidu.com` 的 `BDUSS` 与 `pan.baidu.com` 域名下的 `STOKEN`，实时校验账号和空间后以 `0600` 权限保存到 `baidu_cookie.txt`，并自动关闭临时窗口。
- 仅在通过本机回环地址（`127.0.0.1` / `localhost`）打开网页时启用自动弹窗；无头 NAS 请使用下面的方式二。

### 方式二：手动配置 Cookie（无头 NAS / 兜底）

1. 在浏览器打开并登录 [百度网盘网页版](https://pan.baidu.com/)。
2. 按 `F12` 打开开发者工具，从 `pan.baidu.com` 的请求头或 `Application → Cookies` 中复制 `BDUSS` 和 `STOKEN`（**注意：`STOKEN` 必须在 `pan.baidu.com` 页面下获取**，不要误用 `passport.baidu.com` 的 `STOKEN`）。
3. 在程序同目录新建 `baidu_cookie.txt`（也可在网页向导中粘贴并一键校验保存）：
   ```text
   BDUSS=你的BDUSS; STOKEN=你的STOKEN
   ```
   同样支持通过环境变量 `BAIDU_BDUSS` 和 `BAIDU_STOKEN` 传入。
4. 验证登录是否有效：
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

### 第二步：先做全量秒传命中（推荐，不下载、可断点续传）

```powershell
.\deadseed-rescue-go.exe probe `
  --cookie-file baidu_cookie.txt `
  --manifest candidates.json `
  --data-root D:\BTData `
  --save-dir /deadseed_rescue `
  --state state/probe.jsonl `
  --delay 800ms
```

所有命中的文件会立刻通过百度秒传保存到你的网盘 `/deadseed_rescue/<md5>` 目录，不占用本地下载带宽也不修改原文件；`--state` 会记录进度，中断后重跑同一条命令自动续传（先试跑可加 `--limit 50`）。

### 第三步：下载 → 三重流式校验 → 备份原子替换 → 回写做种

如果已经通过上面的 `probe` 把命中文件存进了网盘，推荐加上 **`--skip-precreate`** 和 **`--pcsgo-bin`**（跳过重复秒传，用 `BaiduPCS-Go` 避开直连 `errno=9019` / `31326` 验证拦截）：

```powershell
.\deadseed-rescue-go.exe rescue `
  --mode=seed `
  --skip-precreate `
  --cookie-file baidu_cookie.txt `
  --manifest download_manifest.json `
  --data-root D:\BTData `
  --save-dir /deadseed_rescue `
  --torrent-dir C:\qBittorrent\BT_backup `
  --stage-dir D:\BTData\.baidu_stage `
  --backup-dir D:\BTData\.baidu_backups `
  --pcsgo-bin D:\tools\BaiduPCS-Go.exe `
  --replace --recheck `
  --qb-url http://127.0.0.1:8080 `
  --state state/baidu_rescue.jsonl `
  --max-consec-errors 10
```

> 若想把「秒传 + 下载校验做种」合在一步完成，去掉 `--skip-precreate` 即可；`--manifest` 同时支持 `{"candidates": [...]}` 和直接 JSON 数组 `[...]` 两种格式。

**安全与校验机制：**
- **三重流式校验**（恒定低内存，大文件不爆内存）：精确文件大小 → 整文件 MD5 对齐 `content_md5` → **仅校验完全落在该文件内部的分片 SHA1**（自动避开多文件种子跨界分片误判）。
- **备份与原子替换**：开启 `--backup-dir` 后，覆盖前会先把旧残片备份至 `<backup-dir>/<BTIH前16位>/<文件路径>`，校验通过再原子替换；失败会自动清理暂存文件。
- **按种子实时重校验 & 熔断**：每切换一个种子自动通知 qBittorrent `recheck`；连续错误达到 `--max-consec-errors`（默认 `10`，设 `0` 关闭）时自动写入 `CIRCUIT_BREAK` 并安全退出。

常用可选参数：
- `--data-root`：本地残片根目录（当与 qBittorrent 记录路径不同时填写）
- `--save-dir`：百度网盘目录，默认 `/deadseed_rescue`
- `--download-dir`：不覆盖原文件时（不加 `--replace`），把下载文件保存到该目录
- `--torrent-dir`：存放 `<BTIH>.torrent` 的目录，用于内部片 SHA1 校验
- `--stage-dir`：独立下载暂存目录
- `--backup-dir`：覆盖前备份旧残片的目录
- `--pcsgo-bin`：`BaiduPCS-Go` 可执行文件路径（每次下载自动使用独立临时 `--saveto` 目录，无需修改全局 `savedir`）
- `--skip-precreate`：跳过秒传，直接从 `<save-dir>/<md5>` 下载已有命中文件（需配合 `--pcsgo-bin`）
- `--replace`：校验通过后替换原残片文件（默认拒绝未校验覆盖）
- `--recheck`：每完成一个种子自动通知 qBittorrent 重新校验做种
- `--max-consec-errors`：连续错误熔断阈值，默认 `10`
- `--delay`：秒传请求间隔，默认 `400ms`（全量扫描推荐 `800ms`）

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

不想记命令时，直接启动网页控制台并打开 `http://127.0.0.1:18920`：

```powershell
.\deadseed-rescue-go.exe ui `
  --cookie-file baidu_cookie.txt `
  --manifest candidates.json `
  --data-root D:\BTData `
  --save-dir /deadseed_rescue `
  --state state/probe.jsonl `
  --seed-manifest download_manifest.json `
  --seed-state state/baidu_rescue.jsonl `
  --seed-log-file logs/baidu_rescue_full.log `
  --torrent-dir C:\qBittorrent\BT_backup `
  --backup-dir D:\BTData\.baidu_backups `
  --stage-dir D:\BTData\.baidu_stage `
  --pcsgo-bin D:\tools\BaiduPCS-Go.exe `
  --delay 800ms
```

需要从局域网访问时加上 `--addr 0.0.0.0:18920`（注意非回环访问会自动禁用远程浏览器弹窗）。

网页端包含 5 个标签页：
- **设置向导（新手首次打开自动进入）**：5 步引导完成配置——
  1. **登录百度网盘**：本机一键弹出独立 Edge/Chrome 窗口自动抓 Cookie（或展开手动粘贴兜底）
  2. **准备死种清单**：测试连接并后台扫描 qBittorrent，或直接指定已有 `.json` 清单
  3. **目录与参数确认**：对比网盘剩余空间、抽检 10 个本地残片是否存在、选择间隔预设并支持一键试跑 20 个
  4. **选择使用模式**：直达全量秒传、生成分享链接或一键注册 `101.saveanna.ru` 密钥
  5. **完成总览**：汇总检查项并一键启动全量秒传（非敏感参数自动保存在 `state/webui_config.json`）
- **秒传命中（闪传获取）**：启动 / 断点续传 / 停止全量秒传任务，实时查看进度条、HIT/MISS/ERROR/SKIP、命中率、入盘容量、涉及种子数、速度与 ETA、错误汇总、记录筛选搜索与日志尾，并自动接管已在运行的任务。
- **下载校验做种**：启停下载救援任务（支持勾选跳过秒传、备份原子替换、按种子 `recheck`、设置熔断阈值），实时展示已救活进度、下载速率、内部片 SHA1 校验结果、熔断状态与下载日志尾。
- **生成分享链接**：从 `state/probe.jsonl` 命中记录导出 `.deadseed.json` 清单或生成百度分享链接，并可一键填入 `101.saveanna.ru` 提交框。
- **101.saveanna.ru 联动**：注册获取站点密钥、查询已通过的百度网盘链接、提交新的分享链接。

> **NAS / 多千种 qBittorrent 提示**：若 qBittorrent 挂载数千个死种出现内存占满或 `8080` 卡死无响应，建议关闭「队列忽略慢速种子」（`IgnoreSlowTorrentsForQueueing=false`），并适度收敛并发（例如 `MaxActiveDownloads=20`、`MaxActiveUploads=60`、`MaxActiveTorrents=120`、`MaxConnections=800`、`MaxConnectionsPerTorrent=30`）。

---

## 9. 常见问题与错误码

| 错误码 / 现象 | 含义 | 处理办法 |
| :--- | :--- | :--- |
| `-6` / `112` | 登录已过期 | 重新从浏览器获取 `BDUSS` 和 `STOKEN` 更新 `baidu_cookie.txt` |
| `31326` / `31119` | 下载被限流或触发防盗链 | 降低操作频率，或加上 `--pcsgo-bin` 使用 `BaiduPCS-Go` 下载 |
| `9019`（`need verify`） | 百度直连 `filemetas` 下载接口触发验证拦截 | 加上 `--pcsgo-bin` 改用 `BaiduPCS-Go` 下载（可搭配 `--skip-precreate`） |
| `CIRCUIT_BREAK` | 连续失败达到 `--max-consec-errors` 触发熔断 | 检查 Cookie、`BaiduPCS-Go` 登录状态或网络，修复后重跑原命令自动续传 |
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
