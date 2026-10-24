# pkgmirror Go 镜像设计

> 为现有离线镜像扩展 Go 安装包（官方发行归档）与 Go 模块（GOPROXY 协议）
> 镜像能力。外网客户端 `download golang` 按需下载工具链归档，`download
> gomod` 解析项目 go.sum 精确拉取模块三件套；内网服务端按官方 flat 布局
> 分发归档、按 module proxy 协议提供静态与合成端点。纯增量，无新第三方
> 依赖，复用 Basic auth、上传幂等、manifest 契约与页面框架。

## 1. 目标与范围

1. 内网服务端提供 `dl.google.com/go` 同布局的 Go 安装包镜像（flat 目录），
   mise / asdf-golang 换镜像变量直接可用，浏览页可手工下载；
2. 内网服务端提供 module proxy 协议子集（`.mod`/`.zip`/`.info` 静态文件 +
   `@v/list`/`@latest` 目录扫描合成），内网 `GOPROXY` 指向镜像后
   `go build` / `go mod download` / `go install pkg@latest` 直接可用；
3. 外网机按需下载指定 Go 版本的发行归档与项目 go.sum 对应的模块闭包，
   U 盘拷入内网一键上传；
4. 复用现有 Basic auth、上传幂等、manifest 契约与页面框架。

不做：GOTOOLCHAIN=auto 的工具链模块镜像（内网 sumdb 不可达时官方机制
必然失败，定死 `GOTOOLCHAIN=local`，需要新 Go 版本时人工 `download
golang` 补装）、`download gomod -r` 对 go.mod 文件的输入（依赖闭包由
go.sum 保证，同 pypi 精确清单口径）、MVS 版本选择与 module graph
pruning 复刻（递归展开用全量边超集替代）、go.sum 哈希（h1）校验（内网
go 命令按 go.sum 校验 zip 兜底，外网端 sha256 记账）、msi / pkg 安装器、
gvm / golang.org/dl 辅助命令接入、sumdb 转发（`/mirror/goproxy/sumdb/` 不实现，
404 即回退）、HTTPS。

## 2. 与 python / node / npm 镜像的差异

- **Go 安装包 ≈ node 的简化版**：官方元数据 `go.dev/dl/?mode=json&include=all`
  与 node index.json 同为稳定 JSON 接口，但布局是 flat（无按版本目录、无
  SHASUMS256.txt），sha256 内嵌在 JSON 的 files 条目里，客户端免解析校验
  清单；单版本全平台 39 个归档（node 是 6 个），默认按主流平台白名单过滤
  （见 §3）；
- **`.sha256` 伴随文件零成本**：mise 校验依赖 `{归档}.sha256`（纯 hex 小写，
  已实测官方存在同格式文件），服务端上传成功即写 `.sha256` 缓存，路由
  直接命中，无需客户端下载或服务端新增逻辑；
- **Go 模块 ≈ npm 的简化版（服务端）**：npm 必须重写 packument 的 tarball
  地址；goproxy 的 `.mod`/`.zip`/`.info` 原样存储原样返回，服务端零重写；
  新增的只有 `@v/list`/`@latest` 两个目录扫描合成端点（同 simple 页面
  动态生成的思路）；
- **Go 模块 ≈ pypi 精确清单（下载端）**：go.sum 本身就是精确闭包清单
  （每模块的 mod/zip 哈希齐全），解析后直接拉取，不需要外部 go 二进制，
  比 npm 的 lock 模式还少一层工具依赖；
- **路径转义**：模块路径大写字母按代理协议转义为 `!` + 小写
  （`github.com/Azure` → `github.com/!azure`），服务端 URL 层解码映射，
  存储用原始路径（同 npm 存原始包名的做法，浏览页友好）；
- **404 语义**：module proxy 协议要求缺失资源返回 404/410（go 命令据此
  回退或报错），现有 404 + HTML 提示页做法兼容。

## 3. 命令行

### 3.1 download golang

```
pkgmirror download golang <版本>... [--platform LIST] [--arch LIST]
                          [--src] [--all-platforms]
                          [--dist-url URL] [--proxy URL] [-o 目录]
```

- 版本形式：`1.23`（该 minor 最新 patch）、`1.23.4`（精确）、`1`（主版本
  最新），逗号分隔可多个；无 LTS 概念，不支持 `--lts`；rc 等非 stable
  条目排除（同 pypi 预发布口径）；
- 元数据固定拉取 `https://go.dev/dl/?mode=json&include=all`（约 2MB，
  含历史版本；默认 `?mode=json` 只返回当前两个 stable 版本，不够选老版本），
  不可配置；国内网络不畅时用 `--proxy`；
- **平台过滤（默认白名单，两维度独立）**：
  - 未给出的维度套白名单：os ∈ {linux, darwin, windows}，arch ∈
    {amd64, arm64}，即默认 6 个归档 ≈ 420MB；
  - 显式给出的维度精确匹配 JSON 的 `os`/`arch` 字段：`--platform freebsd
    --arch 386` 只下 freebsd-386；只给 `--platform linux` 仍套 arch 白名单
    （linux-amd64/arm64），避免拉满该平台全部 15 个架构；
  - 组合在 files 里缺失（如 darwin-386）安静跳过；整体过滤结果为空时报错；
  - `--all-platforms` 跳过白名单取全部归档（39 个，≈2.7GB）；
- `--platform` 取值与 JSON/现有 python 侧一致（`linux,darwin,windows`，
  macos 为 darwin 别名）；`--arch` 归一到 `amd64/arm64`（x86_64/aarch64
  为别名）；
- kind 固定只取 `archive`（unix tar.gz / windows zip）；`--src` 追加
  `kind=source` 条目（每目标版本一个）；
- `--dist-url` 归档根三级来源：命令行 > client.toml `golang-dist-url` >
  `GOLANG_DIST_URL` > `https://dl.google.com/go`（国内可配
  `https://mirrors.aliyun.com/golang`，flat 同布局）；
- 下载按 JSON 内嵌 sha256 校验后落盘 `{out}/golang/{filename}`，
  `--proxy`、`-o`、manifest 增量合并沿用现有机制。

### 3.2 download gomod

```
pkgmirror download gomod [-r go.sum] [模块@版本]...
                         [--goproxy URL] [--proxy URL] [-o 目录]
```

- `-r` 接受 go.sum（逐行解析 `模块 版本[.mod] h1:哈希`，版本并集去重，
  空行与 `#` 注释忽略）；与命令行模块可并用（并集）；
- 命令行支持四种形式：裸模块名（自动查询上游 `@latest` 端点取最新稳定
  版）、`模块@latest`（显式等价）、`模块@v1.8`（minor 前缀，拉 `@v/list`
  取该线最新稳定 patch，预发布排除）、`模块@v1.8.1`（精确）。版本发现
只用上游 proxy 的官方端点，不依赖本地 go 命令；
- 命令行目标递归展开依赖闭包：下载各模块 `.mod` 时解析其中的 `require`
  声明（单行与块两种语法、注释与 indirect 标记忽略、replace 是主模块概
  念不参与），全量边集合入队下载。不做 MVS 选版——MVS 只会从 require
  边版本集合里选，全量边集合是可靠超集，内网任何解析结果都在镜像内，
  且避开 module graph pruning 的语义差异；`-r go.sum` 模式不做展开
  （闭包由清单自身保证）；
- 每个模块@版本统一拉三件套：`.mod`、`.zip`、`.info`（info 仅几十字节，
  供 `go list -m -u` 与 @latest 合成）；`.zip` 不做 h1 校验（内网 go 命令
  按 go.sum 校验兜底），下载时算 sha256 记入 manifest（与服务端契约一致）；
- go.sum 是模块图超集（含未进 build list 的版本），全量下载宁多勿漏；
- `--goproxy` 三级来源：命令行 > client.toml `goproxy` > `GOPROXY` 环境变量
  （取逗号分隔首段，忽略 `direct`）> `https://proxy.golang.org`（国内可配
  `https://goproxy.cn`）；
- 上游请求路径 `{goproxy}/{转义后模块}/@v/{版本}.{mod|zip|info}`，大写
  字母转义为 `!` + 小写（协议规定）；
- 落盘 `{out}/gomod/{模块}/@v/{版本}.{ext}`（原始模块路径嵌套目录）。

## 4. 服务端

### 4.1 存储布局（root 目录）

```
data/
├── pypi/ ... python/ ... npm/ ... node/ ...   （现有）
├── golang/go1.23.4.linux-amd64.tar.gz         # flat，与 dl.google.com/go 同布局
└── gomod/{模块路径}/@v/
    ├── v1.9.1.mod
    ├── v1.9.1.zip
    └── v1.9.1.info
```

- 伴随 `.sha256` 缓存沿用现有机制（golang 归档的 `.sha256` 即 mise 校验
  依赖的伴随文件，格式逐字节一致）；启动时初始化目录列表加入 `golang/`、
  `gomod/`。

### 4.2 路由（经现有 Basic auth 中间件）

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/browse/golang/` | Go 安装包浏览页（版本、文件、大小） |
| GET | `/mirror/golang/{file}` | 归档下载；404 返回提示页"外网执行 download golang 补同步" |
| GET | `/mirror/goproxy/{模块}/@v/{版本}.{mod\|zip\|info}` | 模块文件，`http.ServeFile` |
| GET | `/mirror/goproxy/{模块}/@v/list` | 目录扫描合成：`@v/` 下文件名取版本并集，每行一个 |
| GET | `/mirror/goproxy/{模块}/@latest` | 最大版本的 `.info` 内容；缺失时合成 `{"Version":"..."}` |
| GET | `/browse/gomod/` | 模块浏览列表（递归扫描含 `@v` 的目录） |
| GET | `/browse/gomod/{模块}/` | 模块详情页：文件列表（链接指向 `/mirror/goproxy/` 协议端点） |

- 路径解析用 `r.URL.EscapedPath()` + `url.PathUnescape`（npm 的 `%2F`
  手法）：模块路径段还原后再做 `!x` 大写解码；`!` 后非字母视为非法；
- 模块路径白名单：整体 `字母数字开头`，段字符限 `[A-Za-z0-9._~-]`，段
  非空且不为 `.`/`..`，防路径穿越；
- 模块文件名白名单：`^v[A-Za-z0-9.+-]+\.(mod|zip|info)$`；golang 归档
  文件名沿用 `fileRe`；
- 缺失资源一律 404 + HTML 提示页（module proxy 协议只看状态码，body 供
  人工排障）；
- 首页统计新增 Go 版本数与 Go 模块数；导航 Go 区（安装包 / Go 模块）；
  首页新增两块接入配置（见 §6）；上传表单 type 增加 `golang`/`gomod`。

### 4.3 上传接口

`/api/upload` 的 multipart 表单新增分支：

| 字段 | 说明 |
| --- | --- |
| `type` | 新增枚举值 `golang`、`gomod` |
| `name` | type=gomod 时的模块路径（必填，原始大小写；不从文件名反推：版本文件名不含模块路径） |
| `sha256` / `file` | 同现有语义 |

- type=golang 落盘 `golang/{filename}`，不使用 name/tag；
- type=gomod 落盘 `gomod/{name}/@v/{filename}`；
- 幂等跳过与 409 冲突复用 `storeUpload`。

## 5. manifest 契约变更

- `File.Type` 新增 `"golang"`（不使用 name/tag）与 `"gomod"`（`Name` 必填，
  模块路径原始大小写，`Tag` 不使用）；
- `manifest.Load` 校验分支同步扩展；upload 客户端零改动（字段透传）。

## 6. 内网接入

```bash
# Go 模块代理（go build / go mod download / go install 直接可用）
export GOPROXY=http://user:pass@host:19999/mirror/goproxy
export GOSUMDB=off            # go.sum 完整时普通模块免 sumdb 校验
export GOTOOLCHAIN=local      # 工具链不走下载，新版本人工 download golang 补装
```

```bash
# Go 安装包（版本管理器二选一）
export MISE_GO_DOWNLOAD_MIRROR=http://user:pass@host:19999/mirror/golang   # mise
export GO_DOWNLOAD_MIRROR=http://user:pass@host:19999/mirror/golang        # asdf-golang
```

- `GOSUMDB=off` 后 go 命令信任镜像并把哈希写入 go.sum；仅 GOTOOLCHAIN=auto
  的工具链下载在 off 下必然失败（官方机制强制 sumdb），故定 local；
- gvm 与 golang.org/dl 辅助命令不支持自定义镜像，走浏览页手工下载解压。

## 7. 验收与验证

- 单元测试：dl JSON 解析、版本 spec 解析、Select 白名单默认 6 归档 /
  显式平台精确匹配 / 组合缺失跳过 / 空结果报错 / rc 排除 / --src /
  --all-platforms；模块路径转义与解码（大写往返、非法 `!` 拒绝）、
  ValidModulePath（穿越拒绝）、go.sum 解析（mod/zip 行、extra 行去重、
  注释空行）、版本比较（semver / pseudo / +incompatible）、LatestStable
  与 IsStablePrefix（预发布排除、+incompatible 稳定）、ParseRequires
  （单行/块语法、注释、伪版本、非法行跳过）、命令行引用四形式分类与
  @latest/@v/list 解析（httptest 模拟上游，含 404 与无匹配前缀）、
  `@v/list` 与 `@latest` 合成（含 info 缺失兜底）、上传 type=golang/gomod
  的路径与名称校验、路由含 `%2F` 与 `!x` 的解码命中；
- 集成冒烟（真实网络）：`download golang 1.23 --platform darwin` →
  upload → curl 校验归档与 `.sha256`；`download gomod -r 本仓库 go.sum`
  → upload → 起 server → 隔离目录 `GOPROXY` 指镜像 `go mod download`
  全成功、`GOSUMDB=off GOTOOLCHAIN=local go build` 通过；有 mise 时设
  `MISE_GO_DOWNLOAD_MIRROR` 实测装版本；重复 upload 幂等；
- 交叉编译四平台通过。

集成冒烟已完成（2026-10）：golang 归档下载校验、gomod 闭包下载、协议
端点（list/latest/mod/zip/info/404/.sha256 伴随文件）、Basic auth 下
GOPROXY 内嵌凭据、隔离目录 go build 全部通过；裸名 cobra 经 @latest
解析 v1.10.2 并递归展开 7 个模块版本（含 /v2 后缀与伪版本），上传后
内网无 go.sum 的裸 cobra 项目 go mod tidy + go build 端到端通过；mise
装版本未实测（本机无 mise 环境）。

## 8. 风险与约束

1. **GOPROXY 对 http 代理的内嵌凭据**：已实测（go 1.20.7，2026-10）
   `GOPROXY=http://user:pass@host/mirror/goproxy` 内嵌 Basic auth 可用，无凭据
   401 行为正常；早期社区反馈的"拒绝向非 TLS 代理发送凭据"未复现，
   若特定 go 版本出现 401，兜底同现有口径：匿名部署或浏览页手工下载。
2. **GOTOOLCHAIN=auto 内网不可用**：工具链作为 `golang.org/toolchain` 模块
   经 GOPROXY 下载，校验强制走 GOSUMDB，off 即失败、GOPRIVATE 无法豁免
   （官方文档确认）。定死 local，不做 sumdb 镜像（需缓存签名记录与
   转发端点，复杂度与 10 人规模收益不成比例）。
3. **`?mode=json` 无版本化承诺**：与 node index.json、uv 元数据同口径，
   解析失败报错提示升级 pkgmirror。
4. **go.sum 超集语义**：闭包由清单自身保证，内网改 go.mod 引入新依赖时
   需外网补下载（同 pypi 精确清单模式语义）。
5. **大小写不敏感文件系统**：模块路径存原始大小写，两个仅大小写不同的
   模块同镜像时在 macOS/Windows 上互撞；Go 模块生态实际不出现此情形
   （代理协议的 `!x` 转义本就为规避它而生）。
6. **归档体积**：白名单默认 6 个 ≈420MB，`--all-platforms` 39 个 ≈2.7GB，
   按需 `--platform` 控制。
