# pkgmirror npm 镜像设计

> 为现有 uv/pip 离线镜像扩展 npm 包镜像能力。内网服务端提供标准 registry
> 协议（packument + tarball），npm / pnpm / yarn 均可直接接入；外网客户端
> `download npm` 调用外网机的 npm 解析依赖并下载，经 upload 进入内网。
> 实现为纯增量：纯标准库，无新第三方依赖，服务端不引入索引状态。

## 1. 目标与范围

1. 内网服务端提供 npm registry 协议子集镜像，内网 `npm install`（及
   pnpm / yarn，配好 registry 后）直接安装；
2. 外网机按需下载指定 npm 包及其全部传递依赖（含 scoped 包、平台二进制
   optional 包），U 盘拷贝进内网后一键上传；
3. 复用现有 Basic auth、上传幂等、manifest 契约与页面框架。

不做：`npm publish`、search / audit / dist-tags 修改等非安装接口（404 即可，
npm 对这些请求失败不阻塞安装）、pnpm-lock / yarn.lock
的下载端解析器（统一用 npm 生成 lock，见 §7）、HTTPS。

## 2. 与 PyPI 镜像的本质差异

pip 只需要 PEP 503 simple 文件列表页，服务端扫描目录即可动态生成，元数据
无需镜像。npm 的依赖解析发生在客户端：

- `npm install` 必须先取 packument（`GET /{包名}` 的 JSON，含全部版本的
  依赖关系、`dist.tarball`、`dist.integrity`），服务端无法从裸 tarball
  目录合成 → **packument 本身是必须下载、上传、存储的镜像数据**；
- packument 内的 `tarball` URL 指向官方源，服务端返回前必须重写为本镜像
  地址，否则 npm 绕过镜像直连外网；
- scoped 包（`@scope/name`）请求路径为 `/{scope}%2F{name}`，`%2F` 在 Go
  的 `r.URL.Path` 中已解码为 `/`，服务端须用 `r.URL.EscapedPath()` 还原；
- npm 不支持 URL 内嵌凭据，接入用 `.npmrc` 的 `_auth`（Basic 的 Base64），
  服务端 Basic auth 中间件无需改动（npm 发送的就是标准 Basic 头）。

## 3. 命令行

```
pkgmirror download npm <包名[@版本range]>... [-r package.json]
                      [--registry URL] [--platform linux] [--arch x86_64]
                      [--node 18.20.1] [--proxy URL] [-o 目录] [--config client.toml]
```

- 包名支持裸名（npm 解析最新满足版）与 semver range（如 `lodash@^4`、
  `typescript@5.6.0`），与 pypi 侧 `包名==版本` 的定位对应；
- `-r` 接受 package.json 或 **package-lock.json**（按内容识别：有
  `lockfileVersion` 字段为 lock，有 `dependencies` 无该字段为 package.json），
  两者行为见 §6；
- package.json 默认收 dependencies + devDependencies + optionalDependencies
  全量（离线环境需完整构建链）；
- `--platform` / `--arch` 过滤 lock 中标注 `os` / `cpu` 的平台二进制包
  （esbuild、@swc/core 类），无标注的不过滤；
- `--node` 校验目标 Node.js 版本（详见 §6.4）：多目标逗号分隔，每个目标
  都必须满足各包 engines.node；`18` 按 18.0.0 保守校验；
- `--registry` 三级来源：命令行 > client.toml `registry` >
  `NPM_CONFIG_REGISTRY` > 官方源（https://registry.npmjs.org），
  与 PyPI 的 `--index-url` 链各自独立。

## 4. 服务端

### 4.1 存储布局（root 目录）

```
data/
├── pypi/...        （现有）
├── python/...      （现有）
└── npm/{包名}/     # scoped 包为 npm/@scope/name/ 一层目录（扁平）
    ├── packument.json        # 固定文件名，corgi 版（见 §6）
    └── {name}-{version}.tgz  # 文件名与官方一致（scoped 包名不含 scope 前缀）
```

- 伴随 `.sha256` 缓存沿用现有机制（客户端上传时写入）；
- 启动时初始化目录列表加入 `npm/`。

### 4.2 路由（经现有 Basic auth 中间件）

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/mirror/npm/{name}` | 返回 `npm/{name}/packument.json`，重写后动态生成 |
| GET | `/mirror/npm/{name}/-/{file}` | tarball 下载，`http.ServeFile`（packument.json 原文件同样经此路由提供，供详情页下载链接） |
| GET | `/browse/npm/` | npm 包浏览列表页（人用） |
| GET | `/browse/npm/{name}/` | npm 包详情页：文件列表（tarball 与 packument 的下载链接、大小、sha256）；浏览页的包名链接指向这里而非 packument 端点 |

- 用 `r.URL.EscapedPath()` 取原始路径：`%2F` 解码后按 `/-/` 段区分
  packument 与 tarball，再解出完整包名；
- 包名白名单新增 npm 正则：scope 为 `@[a-z0-9-~][a-z0-9-._~]*`，名部分为
  `[a-z0-9-~][a-z0-9-._~]*`，与 PEP 503 的 `nameRe` 相互独立；
- tarball 重写与版本裁剪：`encoding/json` 解为 `map[string]any`，按该包目录下
  实际存在的 `.tgz` 裁剪 `versions` 中未下载的版本，同步清理失效的 `dist-tags`
  （`latest` 被裁掉时指向剩余最高版本），再将保留版本的 `dist.tarball` 替换为
  `http://{请求Host}/mirror/npm/{name}/-/{file}` 后序列化返回（packument 无数值
  敏感字段，精度无损）；packument 不存在时 404 并提示外网补下载（沿用 python
  404 提示页做法）；
- 首页统计与导航新增 npm 包；npm 包浏览页复用 browse 模板；上传表单
  type 增加 `npm` 选项。

### 4.3 上传接口（客户端与网页共用）

`/api/upload` 的 multipart 表单新增 `type=npm` 分支：

| 字段 | 说明 |
| --- | --- |
| `type` | 新增枚举值 `npm` |
| `name` | npm 上传时必填（完整包名，可含 scope）。不从文件名反推：scoped 包的 tarball 文件名不含 scope，反推不可靠 |
| `sha256` / `file` | 同现有语义；文件名白名单沿用 `fileRe`（tgz 与 packument.json 均匹配） |

落盘 `npm/{name}/{filename}`；幂等跳过与 409 冲突逻辑复用 `storeUpload`。

## 5. manifest 契约变更

- `File.Type` 新增 `"npm"`：`Name` 必填（完整包名，可含 scope），`Tag`
  不使用；
- `manifest.Load` 的校验分支同步扩展；
- upload 客户端逻辑零改动（表单字段透传）。

## 6. 客户端 download npm

输入形式自动决定是否需要外部 npm：现成 lock 含全部版本信息，直接解析
下载；裸包名 / range / package.json 需解析，要求外网机 npm ≥ 7。

### 6.1 lock 模式（`-r package-lock.json`，无需 npm）

- 直接解析 `packages` 节点（lockfileVersion 2/3，含嵌套 `node_modules/a/
  node_modules/b` 条目），得到 `name@version` + `integrity` + `os`/`cpu`；
- lock 与命令行包名互斥：lock 是完整依赖闭包，混用语义不清，同时给出
  报错并提示"要么全 lock，要么走解析"；
- `-r yarn.lock` / `pnpm-lock.yaml` 报错：不支持的格式，提示在外网机用
  `npm install --package-lock-only` 从 package.json 生成 npm 格式 lock；
- lock 条目缺 `integrity`（极老 lock）时跳过校验，仍按 sha256 记入清单；
- 非 registry 条目（`git+`、`file:`）逐条警告并跳过：git 依赖内网本就
  无法经 registry 安装，需人工处理；`file:` 为本地路径，无需镜像；
- 下载的版本集合与 lock 逐条一致——解析器模式对裸名取"当前最新满足版"，
  内外网有时间差时可能解析出更新版本，内网按自己的 lock 安装反而 404；
  已有 lock 的团队走本模式最稳。

### 6.2 解析模式（命令行包名 / package.json，需要 npm ≥ 7）

1. 合并命令行包名与 package.json 的依赖写入临时目录的 package.json，
   执行 `npm install --package-lock-only`，解析生成的 lock 后流程与
   6.1 一致；npm 不存在或过旧时报错，同时给出两条路：安装 npm ≥ 7，
   或提供 package-lock.json；
2. 后续步骤与 6.1 相同。

### 6.3 平台过滤、下载与清单（两种模式共用）

1. **平台过滤**：lock 条目标注的 `os` / `cpu` 与 `--platform` / `--arch`
   匹配（别名归一），未标注的不过滤；npm 对平台不符的 optional 包安装时
   自动跳过，过滤不破坏安装；
2. **packument 下载**：`GET {registry}/{name}`（`Accept: application/
   vnd.npm.install-v1+json`，即 corgi 版——npm 自身安装即用此格式，比
   完整版小一个量级），落盘 `{out}/npm/{name}/packument.json`；同一包
   多次下载时取最新，覆盖幂等；
3. **tarball 下载**：按锁定版本从 packument `versions.{v}.dist` 取
   tarball URL 与 integrity；下载时校验 SRI（`sha512-<base64>`，算 sha512
   对比），落盘 `{out}/npm/{name}/{filename}`；manifest 条目存 sha256
   （与服务端契约一致，下载时同步计算）；
4. **清单**：packument 与每个 tarball 各登记一条（type=npm），path 按
   目录内相对路径，与现有增量合并逻辑兼容。

### 6.4 node 版本校验（--node）

与 pypi 的 `--python` 有本质差距：uv 能把目标 Python 版本**参与版本
选择**（`--universal -p`），npm 没有按目标 node 解析的能力，因此
`--node` 只做**下载时校验**，不参与选版——对 lock 已选定的每个版本，
取 packument `versions.{v}.engines.node` 判断兼容性：

- 多目标版本（如 `--node 18,20`）时**每个目标都必须满足**该 range；
- `18` 按 18.0.0 保守校验（engines 写 `>=18.17` 时会拦下，提示给精确
  minor 即可通过）；`18.20` 与 `18.20.1` 补齐 / 原样；
- 违规条目跳过下载、继续扫描，全部包扫完后统一报错（一次列出全部违规，
  packument 本来就要下载，只多耗少量元数据流量）；
- range 为空（多数包不声明 engines）或语法无法解析时视为满足（宽松，
  不因非标语法误杀）；semver range 求值器自实现（node-semver ranges
  子集：比较符、x-range、`~`、`^`、连字符范围、空格 AND、`||` OR、
  预发布段），保持零第三方依赖。

## 6a. 附带变更：download pypi 精确清单模式（免 uv）

同主题的 pypi 侧增强：命令行与 `-r` 合并后全部包为 `name==version`
精确形式时，自动跳过 uv 直接下载（裸名 / range 仍走 uv，未装 uv 时
报错并提示改用精确清单）。

- `-r` 文件与命令行包名可混合，全精确即免 uv；空行与 `#` 注释忽略；
- 精确模式仍访问索引取 simple 文件列表与哈希，只是不需要 uv 二进制；
- **语义差异**：精确模式不解析传递依赖，清单没写的依赖不下载，闭包由
  清单自身保证；缺件时内网安装报错，需补下载；
- 两种模式产物一致（目录布局、manifest、幂等合并），upload 无感知。

## 7. 内网接入（npm / pnpm / yarn 通用）

registry 协议是三者的公共标准，接入只需各自配置（首页配置块按实际 Host
生成，`_auth` 为 `base64(user:pass)`）：

```ini
; .npmrc（npm 与 pnpm 读取）
registry=http://host:8080/mirror/npm/
//host:8080/:_auth=<base64(user:pass)>
```

```yaml
# .yarnrc.yml（yarn berry）
npmRegistryServer: http://host:8080/mirror/npm/
npmAuthIdent: <base64(user:pass)>
```

下载端不做 pnpm-lock / yarn.lock 解析器的理由：依赖版本由 package.json 的
semver 约束决定，npm 解析出的 name@version 集合对内网任何包管理器都有效，
packument 已全量镜像，内网包管理器重新解析也有据可依；都取最新满足版时
解析结果一致，内网解析出未下载版本时 404 提示补下载。

## 8. 验收与验证

- 单元测试：npm 包名 / scope 校验、`EscapedPath` 路由解析（含 `%2F` 与
  tarball `/-/` 段）、lockfile packages 解析（v2/v3、嵌套条目、os/cpu
  过滤、integrity 解码、git/file 条目跳过）、`-r` 文件类型按内容识别、
  packument tarball 重写、semver range 求值（node-semver 各语法形态与
  宽松回退）、`--node` 版本解析、上传 type=npm 的路径与包名校验、npm
  详情页文件列表、pypi 精确清单判定（全精确 / 含裸名 / 混合 / 注释行）；
- 集成冒烟（真实网络）：`download npm` 一个无依赖包 + 一个 scoped 包 +
  一个含平台二进制的包 → upload → 起 server → 隔离目录分别以
  `npm install --registry`、`pnpm install` 验证安装成功；`--node` 用
  engines 严格的包（如 npm@11，`^20.17.0 || >=22.9.0`）验证拦截与放行；
  lock 模式在无 npm 的机器上直接下载验证；pypi 精确清单在无 uv 的机器上
  直接下载验证；项目自带旧 lock 文件时各包管理器对 `resolved` 指向官方源
  的处理行为逐项记录；重复 upload 幂等；
- 交叉编译四平台通过。

## 9. 风险与约束

1. **内网项目自带旧 lock 文件**：lock 的 `resolved` 指向官方源，npm ≥ 8.3
   配置 registry 后会自动替换官方 host。pnpm 已实测（2026-10，pnpm 12）：
   配置 registry 后按 registry 重新解析并从镜像下载，不回源官方；镜像缺包
   时直接 404 报错。yarn 未实测（本机无可用版本），首次接入建议重新生成
   lock 或实测确认。
2. **corgi packument 裁剪**：缺 readme / maintainers 等字段，安装够用；
   `npm view` 类查询拿不到完整信息，可接受。
3. **lockfile 格式演进**：`packages` 节点自 npm 7 起稳定；解析失败时报错
   并提示升级 pkgmirror，与 uv 元数据的处理口径一致。
4. **packument 体积与返回裁剪**：磁盘上保存上游 corgi packument 原文（便于
   后续增量补下其他版本时无需重拉元数据），服务端返回时按磁盘实际存在的
   `.tgz` 动态裁剪 `versions` 与 `dist-tags`，避免无 `package-lock.json` 安装
   时 npm 选到未下载的邻近版本而 404。
5. **--node 只校验不选版**：engines 不兼容时报错需人工调整 range 重新
   解析（npm 无按目标 node 解析的能力）；校验宽松（range 非法视为满足），
   宁可漏报不误杀。
