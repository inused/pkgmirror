# pkgmirror node 安装包镜像设计

> 为现有离线镜像扩展 Node.js 官方发行版（nodejs.org/dist）镜像。外网客户端
> `download node` 按需下载可移植归档与校验清单，内网服务端按官方 dist 目录
> 布局提供，nvm / nvm-windows / n / mise 换镜像变量即可直接安装；
> 同时为 Python 安装包页面补充来源标注。纯增量，无新第三方依赖。

## 1. 目标与范围

1. 外网机按需下载指定 Node 版本的可移植归档（Linux/macOS tar.xz、
   Windows zip）与该版本 `SHASUMS256.txt`，U 盘拷入内网一键上传；
2. 内网服务端按官方 dist 布局（`/mirror/node/vX.Y.Z/`）提供文件，版本管理器与
   浏览页均可直接使用；
3. 内网机器可解压归档配 PATH 直接运行（便携式，无需安装器）；
4. 复用现有 Basic auth、上传幂等、manifest 契约与页面框架。

不做：msi / pkg / exe 安装器与 7z、musl 变体（`linux-x64-musl`）、src /
headers、fnm 与 Volta 接入展示（fnm 布局相同可自行使用
`FNM_NODE_DIST_MIRROR`，Volta 无镜像能力）、HTTPS。

## 2. 与 python / npm 镜像的差异

- **元数据是官方稳定接口**：`{dist}/index.json`（版本、files 平台矩阵、
  lts 代号、内置 npm 版本），比 uv 的 download-metadata.json 可靠；
- **dist 布局本身就是协议**：服务端不需要任何动态生成逻辑（无 PEP 503
  页面、无 packument 重写），静态文件即完整实现；版本管理器按
  `{mirror}/{version}/node-vX-...` 与 `{mirror}/{version}/SHASUMS256.txt`
  请求，布局对齐即全兼容；
- **文件名与标识的平台命名不一致**：index.json 的 files 标识用
  `osx-*`/`win-*`，实际文件名 os 段是 `darwin`/`win`，linux 一致；
  macOS 标识带 `-tar` 后缀（区分 pkg），Windows 带 `-zip`（区分 exe/msi/7z）。

## 3. 命令行

```
pkgmirror download node <版本>... [--lts] [--platform linux] [--arch x86_64]
                      [--dist-url URL] [--proxy URL] [-o 目录]
```

- 版本形式：`22`（主版本最新 patch）、`22.11`（该 minor 最新 patch）、
  `22.11.0`（精确）；`--lts` 下载当前最新 LTS（`lts` 字段非 false 的最大
  版本），与版本参数互斥（同时给出报错，避免指定 22 却静默多下载 24 线）；
  版本与 `--lts` 至少给一个；
- `--platform` 取值 `linux,macos,windows`（pypi 侧原有 linux/windows 之外
  为 node 扩展 macos），`--arch` 取值 `x86_64,aarch64`（amd64/arm64 别名
  沿用）；默认全平台全架构；
- 平台映射（files 标识 → 文件名）：

  | --platform | --arch x86_64 | --arch aarch64 |
  | --- | --- | --- |
  | linux | `linux-x64` → `node-vX-linux-x64.tar.xz` | `linux-arm64` → `...linux-arm64.tar.xz` |
  | macos | `osx-x64-tar` → `node-vX-darwin-x64.tar.xz` | `osx-arm64-tar` → `...darwin-arm64.tar.xz` |
  | windows | `win-x64-zip` → `node-vX-win-x64.zip` | `win-arm64-zip` → `...win-arm64.zip` |

  按整段标识精确匹配，`linux-x64-musl` 等变体自然排除；files 矩阵随版本
  演进（如 win-x86 消失）不影响匹配，缺失时报错并提示换版本；
- `--dist-url` 三级来源：命令行 > client.toml `node-dist-url` >
  `NODE_DIST_URL` > `https://nodejs.org/dist`（国内可配
  `https://cdn.npmmirror.com/binaries/node`，已验证同布局）；
- 每个目标版本额外下载 `{dist-url}/vX.Y.Z/SHASUMS256.txt`，归档按其中
  对应行校验 sha256 后落盘；
- `--proxy`、`-o`、manifest 增量合并沿用现有机制。

## 4. 服务端

### 4.1 存储布局（root 目录）

```
data/
├── pypi/ ... python/ ... npm/ ...   （现有）
└── node/{vX.Y.Z}/
    ├── node-vX.Y.Z-{os}-{arch}.tar.xz|.zip
    └── SHASUMS256.txt
```

- 伴随 `.sha256` 缓存沿用现有机制；启动时初始化目录列表加入 `node/`。

### 4.2 路由（经现有 Basic auth 中间件）

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/browse/node/` | Node 安装包浏览页：版本列表（版本、文件、大小） |
| GET | `/mirror/node/{vX.Y.Z}/{file}` | 文件下载；404 返回提示页"外网执行 download node <版本> 补同步" |

- 版本目录名校验 `^v\d+\.\d+\.\d+$`，文件名沿用 `fileRe` 白名单，
  路径穿越防护沿用；
- 导航 Node.js 区新增"安装包"链接；首页统计新增 Node 版本数；
  首页新增"Node 版本管理器接入"配置块（见 §6）。

### 4.3 上传接口

`/api/upload` 的 multipart 表单新增 `type=node` 分支：

| 字段 | 说明 |
| --- | --- |
| `type` | 新增枚举值 `node` |
| `tag` | 版本号 `vX.Y.Z`（与 python 的 8 位构建标签同字段、不同格式，各自校验） |
| `sha256` / `file` | 同现有语义；SHASUMS256.txt 走同一分支 |

落盘 `node/{tag}/{filename}`，幂等与 409 复用 `storeUpload`。同一版本只
同步部分平台时，SHASUMS256.txt 含其他平台的行，不影响工具按行查找校验。

## 5. manifest 契约变更

- `File.Type` 新增 `"node"`：`Tag` 存版本号 `vX.Y.Z`，`Name` 不使用；
- `manifest.Load` 校验分支同步扩展；upload 客户端零改动（字段透传）。

## 6. 内网接入（版本管理器）

服务端布局与官方 dist 一致，管理器只需把镜像根指向 `/node`。首页按实际
Host 生成（占位凭据按现有 uv 接入块的写法）：

```bash
export NVM_NODEJS_ORG_MIRROR=http://user:pass@host:19999/mirror/node   # nvm（curl，支持 URL 内嵌凭据）
export N_NODE_MIRROR=http://user:pass@host:19999/mirror/node           # n（README 明确支持 URL 内嵌凭据）
export MISE_NODE_MIRROR_URL=http://user:pass@host:19999/mirror/node    # mise（内嵌凭据未确认）
```

```powershell
nvm node_mirror http://host:19999/mirror/node/                          # nvm-windows（写入 settings.txt）
```

各管理器随后 `nvm install 22` / `n 22` / `nvm use 22` / `mise use -g node@22`
即从镜像下载并按 SHASUMS256.txt 校验。fnm 同布局可用（`FNM_NODE_DIST_MIRROR`），
Volta 不支持自定义镜像，其用户走浏览页手工下载解压。

## 7. 附带变更：Python 安装包页面标注

- `/browse/python/` 页标题改为「Python 安装包（python-build-standalone 构建）」，
  cfgbar 下增加说明行：uv 下载的发行版由 Astral 以 CPython 官方源码构建，
  非 python.org 官方安装器；归档可复制到同系统（OS+架构）机器，解压配 PATH
  即可用（Windows 用 `python -m pip`，无 pip.exe；Linux 需 glibc ≥ 2.17）；
- 首页与导航文案同步（首页 sub 已写 "uv Python"，不动）。

## 8. 验收与验证

- 单元测试：index.json 解析与目标选择（主版本最新 patch / minor / 精确 /
  --lts / 无目标报错）、平台→标识→文件名映射（darwin 命名差异、musl 与
  7z/exe 排除、缺失标识报错）、SHASUMS256.txt 解析与校验、上传 type=node
  的版本格式与路径校验、路由与浏览页数据；
- 集成冒烟（真实网络）：`download node 22 --platform linux` → upload →
  curl 校验 `/mirror/node/vX/` 归档与 SHASUMS256.txt → 有 nvm 环境时设
  `NVM_NODEJS_ORG_MIRROR` 实测 `nvm install` 成功；重复 upload 幂等；
- 交叉编译四平台通过。

## 9. 风险与约束

1. **管理器凭据差异**：nvm（curl）与 n 明确支持 URL 内嵌凭据；nvm-windows
   与 mise 对内嵌凭据未确认，启用 Basic auth 后若下载报 401，改为对内网
   匿名部署或浏览页手工下载。不为此改服务端认证模型。
2. **index.json 无版本化承诺**：与 uv 元数据同口径，解析失败报错并提示
   升级 pkgmirror。
3. **归档体积**：单版本全平台约 150MB（6 归档），按需 `--platform` 控制。
4. **--lts 语义**：取当前最大 LTS 版本，不区分代号线；需要特定 LTS 线
   （如 Jod）时直接给主版本号。
