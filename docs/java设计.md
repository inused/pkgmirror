# pkgmirror Java 镜像设计（JDK 安装包 + Maven 仓库）

> 为现有离线镜像扩展 Java 生态能力：JDK 安装包（Adoptium 自动下载 + 任意来源手工目录收录，浏览页下载解压）与 Maven 2 仓库镜像（支持 Release 与 `-SNAPSHOT` 拉取、自动校验和、动态 `maven-metadata.xml`、以及 `mvn deploy` 的 HTTP PUT 发布）。纯增量，无新第三方依赖，保持"单二进制、数据即目录、无数据库"原则。

## 1. 目标与范围

1. **JDK 安装包镜像（`jdk`）**：
   - 外网支持两种获取方式：内置 `download jdk <版本>...` 从 Eclipse Adoptium（Temurin）官方 API 自动下载，或 `download jdk --from-dir <目录>` 直接收录用户从任意渠道手工下载放进目录（支持子目录）的 JDK 归档；
   - 内网服务端按 flat 布局提供 `/mirror/jdk/{file}` 下载与 `/browse/jdk/` 浏览页，内网下载解压配 `JAVA_HOME` 或 `mise link` 即可使用。
2. **Maven 仓库镜像（`maven`）**：
   - 外网支持三种搬运方式：命令行坐标（默认调 `mvn` 精准收依赖闭包、加 `--no-deps` 免 `mvn` 直拉）、`-r pom.xml`（调 `mvn dependency:go-offline`）、`--from-repo <目录>`（直接批量搬运本地 Maven 2 目录）；
   - 默认同时下载源码包（`--sources=true`）与文档包（`--javadoc=true`），上游有就下、返回 404 就跳过；上传时自动检测 `downloads/` 已有文件全部上传；
   - 内网服务端按标准 Maven 2 布局提供 `/mirror/maven/...`（支持 `GET`/`HEAD`/`PUT`），覆盖 Release 与 `-SNAPSHOT` 拉取、自动按需计算缓存 `.sha1`/`.md5`/`.sha256`/`.sha512`、动态合成 artifact 级 `maven-metadata.xml`、以及 `mvn deploy` 发布。
3. **统一能力复用**：复用全站 Basic auth、`/api/upload` 幂等落盘、`manifest.json` 契约、`/api/delete` 预览级联删除与 uFuzzy 浏览页。

不做：Gradle 接入与 `.gradle` 缓存解析、`mise` 在线自动拉取 JDK 协议（`mise-java.jdx.dev` 代理）、HTTPS。

## 2. 关键设计决策

1. **JDK 不做 mise 在线镜像，支持任意来源手工目录收录**：`mise` 对 Java 没有专用镜像变量，依赖内部 `mise-java.jdx.dev` 元数据与多厂商域名劫持。改为内置 Adoptium 自动下载 + `--from-dir` 手工目录一键收录，浏览页识别常见厂商命名中的版本（识别不出显示 `-` 照常下载删除），内网解压配 `JAVA_HOME` 或 `mise link`。
2. **完整支持 `-SNAPSHOT`**：实际项目 `pom.xml` 直接或间接引入 `-SNAPSHOT` 时，不搬运会导致内网拉取失败。下载端与 `--from-repo` 保留 `-SNAPSHOT` 构件及版本级 `maven-metadata.xml`（本地缓存里的 `maven-metadata-<repoId>.xml` 统一重命名为 `maven-metadata.xml`）；服务端仅对 `maven` 下的 `-SNAPSHOT` 目录允许同名覆盖并同步清除旧校验和缓存（Release 构件与其他 6 类镜像仍保持同哈希跳过 / 异哈希 409）。
3. **支持 `mvn deploy`（`PUT /mirror/maven/...`）**：协议即标准 HTTP PUT（经全站 Basic auth），校验和文件与 artifact 级 `maven-metadata.xml` 的 PUT 直接返回 `200 OK`（服务端按主文件实时算校验和、按目录实时合成 artifact 级 metadata），构件与 `-SNAPSHOT/maven-metadata.xml` 原子落盘返回 `201 Created`。
4. **校验和伴随文件按需计算并缓存**：下载端用上游 `.sha1`（无则尝试 `.sha256`）校验完整性，只落盘主构件、不把 `.sha1`/`.md5` 写入 `manifest.json`；服务端对 `.sha1`/`.md5`/`.sha256`/`.sha512` 请求在主文件存在时读缓存或现场计算并写回缓存返回，既减少 60%+ 上传请求，又让网页手工上传的构件自带完整校验和。
5. **嵌套子 `groupId` 保护**：Maven 中 `org.foo:bar`（`org/foo/bar/1.0/`）与 `org.foo.bar:baz`（`org/foo/bar/baz/1.0/`）常共存。目录扫描以"直接子目录含非缓存构件文件"识别 `{version}` 层并继续递归其余子目录；删除 `org.foo:bar` 时仅删其名下各 `{version}` 子目录再向上清理空目录，绝不整删 `org/foo/bar/` 误伤子 `groupId`。
6. **明文 HTTP 极简配置**：本机已实测 Maven 3.9.16 开启官方 `maven-default-http-blocker` 时，用户 `~/.m2/settings.xml` 仅配 `<mirror><id>pkgmirror</id><mirrorOf>*</mirrorOf><url>http://host:19999/mirror/maven</url></mirror>` 即可正常向局域网 HTTP 发出请求、不被阻断，因此首页配置保持极简，不添加冗余的 blocker 覆盖段。

## 3. 命令行

```bash
# JDK 安装包
pkgmirror download jdk <版本>... [--platform LIST] [--arch LIST] [--github-prefix P] [-o DIR]
pkgmirror download jdk --from-dir <目录> [-o DIR]

# Maven 仓库
pkgmirror download maven <g:a[:v[:packaging[:classifier]]]>... [--no-deps] [--sources=true] [--javadoc=true] [--maven-repo URL] [-o DIR]
pkgmirror download maven -r <pom.xml> [--sources=true] [--javadoc=true] [--maven-repo URL] [-o DIR]
pkgmirror download maven --from-repo <本地仓库目录> [-o DIR]

# 删除（与现有 6 类保持一致）
pkgmirror delete jdk <版本|文件名> [--deps] -s http://user:pass@host:19999
pkgmirror delete maven <groupId:artifactId> [--deps] -s http://user:pass@host:19999
```

- `--maven-repo` 三级来源：命令行 > `client.toml` 的 `maven-repo` > `MAVEN_REPO_URL` 环境变量 > `https://repo.maven.apache.org/maven2`。
- 命令行坐标走 `mvn` 时，通过临时 `pom.xml` + 临时 `settings.xml`（自动写入 `--maven-repo` 与代理）+ 隔离 `-Dmaven.repo.local` 执行 `mvn dependency:list -DoutputFile=...`，再沿 `.pom` 追溯 `<parent>` 和 `import` BOM 精准收录，避免混入 `maven-dependency-plugin` 自身插件依赖；`-r pom.xml` 走 `mvn dependency:go-offline` 全量收录依赖与构建插件。

## 4. 存储布局与路由

```
data/
├── jdk/OpenJDK21U-jdk_x64_linux_hotspot_21.0.5_11.tar.gz   # flat，伴随 .sha256
└── maven/{groupPath}/{artifactId}/{version}/{filename}     # 标准 Maven 2 布局，伴随 .sha1/.md5/.sha256/.sha512
```

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET / HEAD | `/mirror/jdk/{file}` | JDK 归档下载（含 `.sha256`）；缺失返回 404 提示页 |
| GET | `/browse/jdk/` | JDK 安装包列表页（版本、文件名、大小、按关键字筛选、删除） |
| GET / HEAD | `/mirror/maven/{gPath}/{a}/maven-metadata.xml[.<hash>]` | 动态扫描版本子目录合成 artifact 级 metadata（及其校验和） |
| GET / HEAD | `/mirror/maven/{gPath}/{a}/{ver}/{file}` | 构件文件静态下载；校验和后缀按需计算缓存；`-SNAPSHOT/maven-metadata.xml` 原样或按时间戳动态合成 |
| PUT | `/mirror/maven/{gPath}/{a}/...` | `mvn deploy` 写入接口（走全站 Basic auth） |
| GET | `/browse/maven/` | Maven 构件列表页（`groupId:artifactId`、文件数、大小、按关键字筛选、删除） |
| GET | `/browse/maven/{groupId}:{artifactId}/` | Maven 构件详情页（按版本分组列出文件、大小、sha256 与下载链接） |

## 5. manifest 契约与上传

- `File.Type` 新增 `"jdk"`（不使用 `Name`/`Tag`）与 `"maven"`（`Name` 为 `groupId:artifactId`，`Tag` 为 `version`）。
- `/api/upload` 新增 `type=jdk` 与 `type=maven` 分支；`maven` 的 `-SNAPSHOT` 版本允许覆盖并清理旧哈希缓存。`upload` 客户端零改动。

## 6. 删除与级联

- `delete jdk`：与 `golang` 完全一致——按版本（如 `21` 或 `21.0.5`）删整组，按文件名删单文件及伴随 `.sha256`（文件名口径支持 `--deps` 扩展为同版本全部归档）。
- `delete maven`：与 `pypi`/`npm`/`gomod` 完全一致——按 `groupId:artifactId` 删除名下各版本子目录并向上清理空父目录（绝不误删嵌套子 `groupId`）；`--deps` 扫描本地 `*.pom` 提取 `<parent>`、`<dependencies>` 与 `<dependencyManagement>` 的 `import` BOM 构建依赖图，复用 `cascadeVictims` 做保守级联（只删不再被其他构件引用的传递依赖）。

## 7. 验收与验证

- `go test -v ./...` 全部通过（含 `internal/jdk`、`internal/maven`、服务端路由/上传/PUT/SNAPSHOT/嵌套 `groupId`/级联删除、客户端单测）；
- `scripts/build.sh` 四平台交叉编译通过，无新增第三方依赖；
- 本机使用 `Apache Maven 3.9.16` 进行真实端到端冒烟：离线拉取 Release 与 `-SNAPSHOT`、`mvn deploy` 发布、自动 `.sha1`/`.md5`、动态 `maven-metadata.xml` 与网页浏览/删除。
