// pkgmirror 是 uv/pip 离线镜像工具：server 子命令提供镜像服务，
// download 与 upload 子命令完成按需下载与上传。
//
// 用法：
//
//	pkgmirror server  [--config server.toml]
//	pkgmirror download python 3.12 [3.12.4 ...] [--platform linux] [--arch x86_64]
//	pkgmirror download pypi --python 3.12 包名==版本... [-r FILE] [-o 目录]
//	pkgmirror download node 22 [--lts] [--dist-url URL] [-o 目录]
//	pkgmirror upload --server http://user:pass@host:port <目录>
package main

import (
	"fmt"
	"log"
	"os"
	"strings"

	flag "github.com/spf13/pflag"

	"pkgmirror/internal/client"
	"pkgmirror/internal/golang"
	"pkgmirror/internal/node"
	"pkgmirror/internal/paths"
	"pkgmirror/internal/server"
)

// Version 是 pkgmirror 版本号，写入 manifest 的 generator 字段。
const Version = "0.1.0"

func main() {
	log.SetFlags(0)
	log.SetPrefix("")
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "server":
		err = runServer(os.Args[2:])
	case "download":
		err = runDownload(os.Args[2:])
	case "upload":
		err = runUpload(os.Args[2:])
	case "delete":
		err = runDelete(os.Args[2:])
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "未知子命令 %q\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	if err != nil {
		log.Fatalf("错误: %v", err)
	}
}

// usage 打印顶层帮助：子命令一览与整体使用流程。
func usage() {
	fmt.Print(`pkgmirror ` + Version + ` - uv/pip 离线镜像工具

用法:
  pkgmirror <server|download|upload|delete> [参数]
  各层级均支持 -h 查看该层用法

子命令:
  server    启动镜像服务端（pip/uv 安装源、npm registry、文件浏览与上传页面），长期运行
  download  按需下载 PyPI 包、CPython/Node 安装包与 npm 包（代理/索引/镜像源可配），产出目录供 upload 上传
  upload    把 download 产出的目录上传到服务端
  delete    删除服务端上的包 / 模块 / 安装包，可选级联删除依赖项

整体流程:
  1. pkgmirror download python 3.12                  下载 Python 安装包
     pkgmirror download pypi --python 3.12 six       下载 PyPI 包
     pkgmirror download npm lodash                   下载 npm 包
     pkgmirror download node 22                      下载 Node 安装包
  2. pkgmirror upload --server http://user:pass@host:port downloads
  3. 使用方配置（一次即可，之后 uv pip install / uv python install 走镜像）:
     export UV_INDEX_URL=http://user:pass@host:port/simple
     export UV_PYTHON_INSTALL_MIRROR=http://user:pass@host:port/python
     npm 接入与 Node 版本管理器接入见服务端首页
`)
}

// usageDownload 打印 download 层帮助：三种下载类型概览与公共能力指引。
// 公共选项实际由 python/pypi/npm 层解析（download 层不直接接受），
// 因此这里只概述能力并指明语法所在层级，避免帮助与行为不符。
func usageDownload() {
	fmt.Print(`用法:
  pkgmirror download <python|pypi|npm|node|golang|gomod> [参数] [选项]
  对各下载类型加 -h 查看各自完整的参数与选项语法

下载类型:
  python  下载 CPython 安装包（供 uv python install 使用）；版本为位置参数（如 3.12 或 3.12.4），支持按操作系统与架构过滤，--all 可下载全部历史补丁版
  pypi    下载 PyPI 包，自动解析全部依赖；包名为位置参数（如 six 或 six==1.17.0），裸包名自动取兼容目标 Python 的最新版，全部写成 包名==版本 时无需 uv 直接下载
  npm     下载 npm 包，自动解析全部依赖（含 scoped 包）；包名为位置参数（如 lodash 或 lodash@^4），-r 可给 package.json 或现成的 package-lock.json（后者无需 npm）
  node    下载 Node.js 官方可移植归档（内网解压配 PATH 即用，版本管理器可直接从镜像安装）；版本为位置参数（如 22 或 22.11.0），--lts 追加当前最新 LTS
  golang  下载 Go 官方发行归档（内网解压配 PATH 即用，mise / asdf-golang 可直接从镜像安装）；版本为位置参数（如 1.23 或 1.23.4），默认只下主流平台，可显式指定任意官方平台
  gomod   下载 Go 模块（.mod/.zip/.info 三件套）供内网 GOPROXY 使用；-r 指定项目 go.sum 即得精确闭包，命令行给裸模块名自动取最新稳定版并按 .mod 递归展开依赖，均无需外部工具

三类下载共有的能力（选项写在资源类型之后，长短参数与语法见各自 -h）:
  HTTP 代理（--proxy，或 HTTP_PROXY/HTTPS_PROXY 环境变量）、
  PyPI 索引切换（--index-url，或 UV_INDEX_URL/PIP_INDEX_URL/pip.conf）、
  npm registry 切换（--registry，npm 层使用）、
  Node dist 源切换（--dist-url，或 NODE_DIST_URL 环境变量，node 层使用）、
  Go 归档源切换（--dist-url，或 GOLANG_DIST_URL 环境变量，golang 层使用）、
  module proxy 源切换（--goproxy，或 GOPROXY 环境变量，gomod 层使用）、
  GitHub 反代（--github-prefix）、客户端配置文件（--config，默认 client.toml）、
  输出目录（-o，默认固定 downloads/，重复执行自动增量合并清单）
`)
}

// usageDownloadNpm 打印 download npm 层帮助。
func usageDownloadNpm() {
	fmt.Print(`用法:
  pkgmirror download npm <包名[@版本range]>... [选项]

下载 npm 包及全部传递依赖（含 scoped 包），内网 npm/pnpm/yarn 配好 registry 后均可安装（接入方式见服务端首页）。

参数与选项:
  包名                 一个或多个，如 lodash、lodash@4、lodash@^4、@babel/core@^7；裸包名由 npm 取最新版
  -r FILE              package.json（依赖全量收 dependencies + devDependencies + optionalDependencies）或现成的 package-lock.json（按内容识别，直接解析，无需本地 npm；与命令行包名互斥）
  -R, --registry URL   npm registry；默认依次取 client.toml、NPM_CONFIG_REGISTRY、官方源
  -p, --platform LIST  按操作系统过滤平台二进制包：linux,windows,darwin；默认全部
  --arch LIST          按架构过滤平台二进制包：x86_64,aarch64；默认全部
  --node LIST          目标 Node.js 版本（如 18 或 18.20.1），校验各包的 engines.node；18 按 18.0.0 保守校验；只校验不选版（npm 无法按目标 node 解析，不兼容时报错人工调整）

裸包名或 package.json 需要外网机装有 npm ≥ 7（负责依赖解析）；现成 package-lock.json 无任何外部依赖。

示例:
  pkgmirror download npm lodash
  pkgmirror download npm lodash@^4 @babel/core
  pkgmirror download npm -r /path/to/package-lock.json --platform windows
  pkgmirror download npm --node 18.20.1 express
`)
}

// usageDownloadNode 打印 download node 层帮助。
func usageDownloadNode() {
	fmt.Print(`用法:
  pkgmirror download node [版本]... [选项]

下载 Node.js 官方发行版（nodejs.org/dist）的可移植归档与官方校验清单 SHASUMS256.txt。
内网解压归档配 PATH 即可用；服务端按官方 dist 目录布局存储，nvm / nvm-windows /
n / mise 换镜像变量即可直接安装（接入配置见服务端首页）。

参数与选项:
  版本                 零个或多个，空格或逗号分隔；22 取该主版本最新补丁，22.11 取该 minor 最新补丁，22.11.0 精确
  --lts                当前最新 LTS 版本（与版本参数互斥，二者取其一）
  -p, --platform LIST  按操作系统过滤：linux,darwin,windows；默认全部
  --arch LIST          按架构过滤：x86_64,aarch64（别名 amd64/arm64）；默认全部
  --dist-url URL       dist 源根地址；默认依次取 client.toml、NODE_DIST_URL、官方源（https://nodejs.org/dist）

只下载可移植归档（linux/macos 为 tar.xz，windows 为 zip），不含 msi/pkg 安装器、
musl 变体与源码。归档按官方 SHASUMS256.txt 校验后落盘。

示例:
  pkgmirror download node 22
  pkgmirror download node --lts --platform linux
  pkgmirror download node 20.18.2 22 --platform linux,darwin --arch x86_64
`)
}

// usageCommonOptions 是 download 两个类型共有的选项说明。
const usageCommonOptions = `公共选项（python/pypi 通用）:
  -i, --index-url URL     PyPI 索引；默认依次取 client.toml、UV_INDEX_URL、PIP_INDEX_URL、pip.conf、官方源
  -g, --github-prefix P   GitHub 反代前缀（Python 安装包与 uv 元数据托管在 GitHub）
  -x, --proxy URL         HTTP 代理；不指定时沿用 HTTP_PROXY/HTTPS_PROXY 环境变量
  -c, --config FILE       客户端配置文件，默认探测当前目录与二进制目录下的 client.toml，模板见 resources/client.example.toml
  -o DIR                  下载产出目录，默认固定当前目录 downloads/；重复下载自动增量合并清单，目录是累积的，过滤条件只影响本次新增`

// usageDownloadGolang 打印 download golang 层帮助。
func usageDownloadGolang() {
	fmt.Print(`用法:
  pkgmirror download golang <版本>... [选项]

下载 Go 官方发行归档（dl.google.com/go 布局），内网解压配 PATH 即用，或由 mise / asdf-golang 从镜像安装。

参数与选项:
  版本                    一个或多个，空格或逗号分隔；1.23 取该 minor 最新补丁版，1.23.4 精确；rc 等预发布排除
  -p, --platform LIST     按操作系统过滤：linux,darwin,windows（macos 为 darwin 别名），也可指定 aix、freebsd 等任意官方平台；未给出时默认 linux,darwin,windows
  --arch LIST             按架构过滤：amd64,arm64（别名 x86_64/aarch64），也可指定 386、mips64le 等；未给出时默认 amd64,arm64
  --src                   每个目标版本追加源码归档（goX.Y.Z.src.tar.gz）
  --all-platforms         平台/架构默认白名单放开为全部官方产物（39 个归档约 2.7GB）
  --dist-url URL          归档镜像源根地址；默认依次取 client.toml golang-dist-url、GOLANG_DIST_URL、官方源（dl.google.com/go）

平台与架构两维度独立过滤：显式给出的维度精确匹配，未给出的维度套默认白名单（共 6 个归档约 420MB）；组合在该版本无产物时跳过（如 darwin 无 386）。

示例:
  pkgmirror download golang 1.23
  pkgmirror download golang 1.23.4 --platform linux --arch amd64
  pkgmirror download golang 1.21 --all-platforms --src
`)
}

// usageDownloadGomod 打印 download gomod 层帮助。
func usageDownloadGomod() {
	fmt.Print(`用法:
  pkgmirror download gomod [-r go.sum] [模块@版本]... [选项]

下载 Go 模块的三件套（.mod / .zip / .info），内网 GOPROXY 指向镜像后 go build / go mod download 直接可用（接入方式见服务端首页）。

参数与选项:
  -r FILE        go.sum 文件路径：本身就是精确闭包清单，逐行解析后全量下载，无需任何外部工具
  模块           裸模块名，自动查询上游 @latest 取最新稳定版，如 github.com/spf13/cobra
  模块@latest    同裸模块名的显式写法
  模块@v1.8      minor 前缀，取该线最新稳定 patch（预发布排除）
  模块@v1.8.1    精确条目
  --goproxy URL  上游 module proxy；默认依次取 client.toml goproxy、GOPROXY 环境变量（取首段 URL）、官方源（proxy.golang.org）

命令行目标（含解析出的版本）会按各模块 .mod 的 require 声明递归展开依赖闭包：全量边集合是可靠超集，内网任何解析结果都在镜像内；-r go.sum 模式不做展开（闭包由清单自身保证）。内网 go 命令按 go.sum 校验 zip 内容。

示例:
  pkgmirror download gomod -r /path/to/go.sum
  pkgmirror download gomod github.com/spf13/cobra
  pkgmirror download gomod github.com/spf13/cobra@v1.8
`)
}

// usageDownloadPython 打印 download python 层帮助。
func usageDownloadPython() {
	fmt.Print(`用法:
  pkgmirror download python <版本>... [选项]

下载 CPython 安装包（供 uv python install 使用）。

参数与选项:
  版本                 一个或多个，空格或逗号分隔；3.12 取该系列最新补丁版，3.12.4 精确到补丁版
  -p, --platform LIST  按操作系统过滤：linux,windows,darwin；默认全部
  --arch LIST          按架构过滤：x86_64,aarch64（别名 amd64/arm64）；默认全部
  --all                对未指定补丁号的版本，下载该系列全部历史补丁版

` + usageCommonOptions + `

示例:
  pkgmirror download python 3.12
  pkgmirror download python 3.12.4 3.13.1 --platform linux --arch x86_64
`)
}

// usageDownloadPypi 打印 download pypi 层帮助。
func usageDownloadPypi() {
	fmt.Print(`用法:
  pkgmirror download pypi <包名[==版本]>... [选项]

下载 PyPI 包，自动解析全部依赖。

参数与选项:
  包名                 一个或多个，也可用 -r 需求文件；带 ==版本 时锁定版本，裸包名自动取兼容目标 Python 版本的最新版
  -P, --python LIST    目标 Python 版本，必填（用于依赖解析与 wheel 过滤，只下载兼容该版本的 wheel；纯 Python 包与 sdist 始终保留）
  -r FILE              需求文件（每行一个包名或 包名==版本）
  -p, --platform LIST  按操作系统过滤 wheel：linux,windows,darwin；默认全部
  --arch LIST          按架构过滤 wheel：x86_64,aarch64；默认全部

` + usageCommonOptions + `

示例:
  pkgmirror download pypi --python 3.12 six
  pkgmirror download pypi --python 3.12 six==1.17.0
  pkgmirror download pypi --python 3.11,3.12 --platform windows -r requirements.in
`)
}

// usageServer 打印 server 层帮助。
func usageServer() {
	fmt.Print(`用法:
  pkgmirror server [--config FILE]

启动镜像服务端，提供 PyPI simple 索引、Python 安装包分发、文件浏览与上传页面，长期运行。

  -c, --config FILE  配置文件路径，默认探测当前目录与二进制目录下的 server.toml，模板见 resources/server.example.toml
`)
}

// usageUpload 打印 upload 层帮助。
func usageUpload() {
	fmt.Print(`用法:
  pkgmirror upload --server URL [选项] [目录]

把 download 产出的目录（含 manifest.json）上传到服务端，已存在且内容相同的文件自动跳过，可重复执行。
目录缺省为 download 的默认产出目录 downloads/；目录或清单不存在时报错。

  -s, --server URL  服务端地址，如 http://user:pass@host:port（端口以服务端配置为准），凭据可直接嵌在地址里
  --user NAME       Basic auth 用户名（URL 已嵌凭据时可省略）
  --pass PASS       Basic auth 密码
`)
}

// usageDelete 打印 delete 层帮助。
func usageDelete() {
	fmt.Print(`用法:
  pkgmirror delete <pypi|npm|gomod> <包名|模块路径> [--deps] [选项]
  pkgmirror delete <python|node|golang> <版本> [选项]

删除服务端镜像上的指定资源，先打印将删清单，确认后执行（-y 跳过确认）。

删除单位:
  pypi 包名            整包目录（全部版本文件）
  npm 包名             整包目录（scoped 含 @scope/ 前缀）
  gomod 模块路径       整模块（@v 三件套全部版本）
  python 版本          该 Python 版本全部平台安装包（3.12.15 精确，3.12 匹配 3.12.*）
  node 版本            该版本目录（v22.14.0 精确，v22 匹配 v22.*）
  golang 版本          该版本全部平台归档（1.23.4 精确，1.23 匹配 go1.23.*）

  --deps               级联删除依赖项：删除目标后，其传递依赖中不再被镜像内
                       其他包引用的一并删除（pypi/npm/gomod 专用，依赖关系从
                       包内元数据实时推导；安装包类型无依赖概念，给出时报错）
  -y, --yes            跳过确认直接删除（脚本用）

  -s, --server URL     服务端地址，如 http://user:pass@host:port，凭据可直接嵌在地址里
  --user NAME          Basic auth 用户名（URL 已嵌凭据时可省略）
  --pass PASS          Basic auth 密码

示例:
  pkgmirror delete pypi requests -s http://user:pass@host:19999
  pkgmirror delete npm lodash --deps -s http://host:19999 --user user --pass pass
  pkgmirror delete gomod github.com/spf13/cobra --deps -s http://host:19999
  pkgmirror delete python 3.12 -y -s http://host:19999
`)
}

// runServer 启动服务端子命令。
//
//	@param args []string 子命令参数（已去掉子命令名）。
//	@return error 配置加载或服务运行失败的原因。
func runServer(args []string) error {
	fs := flag.NewFlagSet("server", flag.ExitOnError)
	fs.Usage = usageServer
	configPath := fs.StringP("config", "c", "", "服务端配置文件路径，默认探测当前目录与二进制目录下的 server.toml")
	fs.Parse(args)
	if *configPath == "" {
		*configPath = paths.FindConfig("server.toml")
	}
	if _, err := os.Stat(*configPath); err != nil {
		log.Printf("提示: 未找到配置文件 %s（当前目录与二进制目录均无），使用默认值（监听 :19999，数据目录在二进制目录下，未启用认证）", *configPath)
	}
	cfg, err := server.LoadConfig(*configPath)
	if err != nil {
		return err
	}
	return server.New(cfg).ListenAndServe()
}

// runDownload 执行下载子命令，按资源类型分发到 python / pypi。
//
//	@param args []string 子命令参数（首项为资源类型 python 或 pypi）。
//	@return error 选项解析或下载失败的原因。
func runDownload(args []string) error {
	if len(args) == 0 {
		usageDownload()
		return fmt.Errorf("请指定下载类型：python、pypi、npm、node、golang 或 gomod")
	}
	// 允许在 download 一层直接求助
	switch args[0] {
	case "-h", "--help", "help":
		usageDownload()
		return nil
	case "python":
		return runDownloadPython(args[1:])
	case "pypi":
		return runDownloadPypi(args[1:])
	case "npm":
		return runDownloadNpm(args[1:])
	case "node":
		return runDownloadNode(args[1:])
	case "golang":
		return runDownloadGolang(args[1:])
	case "gomod":
		return runDownloadGomod(args[1:])
	default:
		return fmt.Errorf("未知的下载类型 %q（应为 python、pypi、npm、node、golang 或 gomod）", args[0])
	}
}

// dlFlags 汇总 download 各子命令共享的选项定义。
type dlFlags struct {
	fs           *flag.FlagSet
	platforms    *string
	archs        *string
	indexURL     *string
	registry     *string
	distURL      *string
	goproxy      *string
	githubPrefix *string
	proxy        *string
	configFile   *string
	outDir       *string
}

// newDownloadFlags 注册各子命令共有的选项。
//
//	@param name string 子命令名（python、pypi 或 npm）。
//	@return dlFlags 已注册公共选项的选项集。
func newDownloadFlags(name string) dlFlags {
	fs := flag.NewFlagSet("download "+name, flag.ExitOnError)
	// 该层 -h 只展示本层用法；由入口再指定各资源类型的专属帮助；
	// StringP 绑定单字母短参数（与长参数同一变量），单字母的 -o 也
	// 须以 shorthand 注册才会被 pflag 解析
	return dlFlags{
		fs:           fs,
		platforms:    fs.StringP("platform", "p", "", "按操作系统过滤（linux/windows/darwin），逗号分隔，默认全部"),
		archs:        fs.String("arch", "", "按架构过滤（x86_64/aarch64，别名 amd64/arm64），逗号分隔，默认全部"),
		indexURL:     fs.StringP("index-url", "i", "", "PyPI 索引地址"),
		registry:     fs.StringP("registry", "R", "", "npm registry 地址（download npm 使用）"),
		distURL:      fs.String("dist-url", "", "发行归档镜像源根地址（node / golang 子命令使用）"),
		goproxy:      fs.String("goproxy", "", "上游 Go module proxy 地址（download gomod 使用）"),
		githubPrefix: fs.StringP("github-prefix", "g", "", "GitHub 反代前缀"),
		proxy:        fs.StringP("proxy", "x", "", "HTTP 代理地址，如 http://127.0.0.1:7890"),
		configFile:   fs.StringP("config", "c", paths.FindConfig("client.toml"), "客户端配置文件路径，不存在则跳过"),
		outDir:       fs.StringP("o", "o", "", "下载产出目录，默认固定 downloads/"),
	}
}

// resolveCommon 按三级来源合成公共配置。
//
//	@param f dlFlags 选项集（须已 Parse）。
//	@return client.DownloadCommon 合成后的公共配置。
//	@return error 配置文件解析失败的原因。
func (f dlFlags) resolveCommon() (client.DownloadCommon, error) {
	cfg, err := client.LoadClientConfig(*f.configFile)
	if err != nil {
		return client.DownloadCommon{}, err
	}
	return client.DownloadCommon{
		Platforms:    splitList(*f.platforms),
		Archs:        splitList(*f.archs),
		IndexURL:     client.ResolveIndexURL(*f.indexURL, cfg.IndexURL),
		Registry:     client.ResolveRegistry(*f.registry, cfg.Registry),
		DistURL:      client.ResolveNodeDistURL(*f.distURL, cfg.NodeDistURL),
		GoDistURL:    client.ResolveGolangDistURL(*f.distURL, cfg.GolangDistURL),
		GoProxyURL:   client.ResolveGoProxy(*f.goproxy, cfg.GoProxyURL),
		GitHubPrefix: firstNonEmpty(*f.githubPrefix, cfg.GitHubPrefix, os.Getenv("GITHUB_PREFIX")),
		Proxy:        firstNonEmpty(*f.proxy, cfg.Proxy),
		OutDir:       *f.outDir,
		Version:      Version,
	}, nil
}

// runDownloadNpm 执行 download npm 子命令（位置参数为 包名[@range] 列表）。
//
//	@param args []string 子命令参数（已去掉资源类型）。
//	@return error 选项解析或下载失败的原因。
func runDownloadNpm(args []string) error {
	f := newDownloadFlags("npm")
	reqFile := f.fs.StringP("r", "r", "", "package.json 或 package-lock.json 路径（lock 免 npm，与命令行包名互斥）")
	nodes := f.fs.String("node", "", "目标 Node.js 版本，逗号分隔（如 18 或 18.20.1），校验包的 engines.node")
	f.fs.Usage = usageDownloadNpm
	f.fs.Parse(args)
	common, err := f.resolveCommon()
	if err != nil {
		return err
	}
	opts := client.DownloadNpmOptions{DownloadCommon: common, LockFile: *reqFile, Packages: f.fs.Args()}
	for _, v := range splitList(*nodes) {
		nv, err := client.ParseNodeVersion(v)
		if err != nil {
			return err
		}
		opts.Nodes = append(opts.Nodes, nv)
	}
	if opts.OutDir == "" {
		opts.OutDir = "downloads"
	}
	client.PkgMirrorUAVersion = Version
	nodeDesc := "不限"
	if len(opts.Nodes) > 0 {
		nodeDesc = strings.Join(opts.Nodes, ",")
	}
	log.Printf("npm registry: %s，目标 node: %s，代理: %s", opts.Registry, nodeDesc, proxyDesc(opts.Proxy))
	return client.RunDownloadNpm(opts)
}

// runDownloadNode 执行 download node 子命令（位置参数为版本列表）。
//
//	@param args []string 子命令参数（已去掉资源类型）。
//	@return error 选项解析或下载失败的原因。
func runDownloadNode(args []string) error {
	f := newDownloadFlags("node")
	f.fs.Usage = usageDownloadNode
	lts := f.fs.Bool("lts", false, "追加下载当前最新 LTS 版本")
	f.fs.Parse(args)
	common, err := f.resolveCommon()
	if err != nil {
		return err
	}
	opts := client.DownloadNodeOptions{DownloadCommon: common, LTS: *lts}
	for _, v := range f.fs.Args() {
		for _, item := range splitList(v) {
			spec, err := node.ParseSpec(item)
			if err != nil {
				return err
			}
			opts.Versions = append(opts.Versions, spec)
		}
	}
	// --lts 与版本参数互斥：显式指定版本时再静默附带最新 LTS 会混入
	// 意料之外的版本（如指定 22 却多下载 24），直接拒绝并提示二选一
	if len(opts.Versions) > 0 && *lts {
		return fmt.Errorf("--lts 与版本参数互斥：要最新 LTS 单独用 --lts，要指定版本只写版本")
	}
	if len(opts.Versions) == 0 && !*lts {
		return fmt.Errorf("请指定 Node 版本（如 22 或 22.11.0）或 --lts")
	}
	if opts.OutDir == "" {
		opts.OutDir = "downloads"
	}
	client.PkgMirrorUAVersion = Version
	log.Printf("Node dist 源: %s，目标: %s%s，代理: %s", opts.DistURL,
		strings.Join(specStrings(opts.Versions), ","),
		map[bool]string{true: " +lts", false: ""}[*lts], proxyDesc(opts.Proxy))
	return client.RunDownloadNode(opts)
}

// specStrings 把版本目标列表转为描述串（日志用）。
func specStrings(specs []node.Spec) []string {
	out := make([]string, len(specs))
	for i, s := range specs {
		out[i] = s.String()
	}
	return out
}

// runDownloadGolang 执行 download golang 子命令（位置参数为版本列表）。
//
//	@param args []string 子命令参数（已去掉资源类型）。
//	@return error 选项解析或下载失败的原因。
func runDownloadGolang(args []string) error {
	f := newDownloadFlags("golang")
	f.fs.Usage = usageDownloadGolang
	src := f.fs.Bool("src", false, "每个目标版本追加源码归档（goX.Y.Z.src.tar.gz）")
	allPlat := f.fs.Bool("all-platforms", false, "平台白名单放开为全部官方平台/架构产物")
	f.fs.Parse(args)
	common, err := f.resolveCommon()
	if err != nil {
		return err
	}
	opts := client.DownloadGolangOptions{DownloadCommon: common, Src: *src, AllPlatforms: *allPlat}
	// 版本作为位置参数：每个参数支持逗号分隔多个版本
	for _, v := range f.fs.Args() {
		for _, item := range splitList(v) {
			spec, err := golang.ParseSpec(item)
			if err != nil {
				return err
			}
			opts.Versions = append(opts.Versions, spec)
		}
	}
	if len(opts.Versions) == 0 {
		return fmt.Errorf("请指定 Go 版本（如 1.23 或 1.23.4）")
	}
	if opts.OutDir == "" {
		opts.OutDir = "downloads"
	}
	client.PkgMirrorUAVersion = Version
	var specDesc []string
	for _, spec := range opts.Versions {
		specDesc = append(specDesc, spec.String())
	}
	log.Printf("Go 归档源: %s，目标: %s，代理: %s", opts.GoDistURL,
		strings.Join(specDesc, ","), proxyDesc(opts.Proxy))
	return client.RunDownloadGolang(opts)
}

// runDownloadGomod 执行 download gomod 子命令（位置参数为 模块@版本 列表）。
//
//	@param args []string 子命令参数（已去掉资源类型）。
//	@return error 选项解析或下载失败的原因。
func runDownloadGomod(args []string) error {
	f := newDownloadFlags("gomod")
	f.fs.Usage = usageDownloadGomod
	reqFile := f.fs.StringP("r", "r", "", "go.sum 文件路径（模块闭包清单）")
	f.fs.Parse(args)
	common, err := f.resolveCommon()
	if err != nil {
		return err
	}
	opts := client.DownloadGomodOptions{DownloadCommon: common, GoSumFile: *reqFile, Modules: f.fs.Args()}
	if opts.OutDir == "" {
		opts.OutDir = "downloads"
	}
	client.PkgMirrorUAVersion = Version
	log.Printf("module proxy 源: %s，go.sum: %s，命令行模块: %d 个，代理: %s",
		opts.GoProxyURL, reqDesc(*reqFile), len(opts.Modules), proxyDesc(opts.Proxy))
	return client.RunDownloadGomod(opts)
}

// reqDesc 把 -r 文件路径转为日志描述（空为"未指定"）。
//
//	@param path string -r 参数值。
//	@return string 日志描述。
func reqDesc(path string) string {
	if path == "" {
		return "未指定"
	}
	return path
}

// runDownloadPython 执行 download python 子命令（位置参数为版本列表）。
//
//	@param args []string 子命令参数（已去掉资源类型）。
//	@return error 选项解析或下载失败的原因。
func runDownloadPython(args []string) error {
	f := newDownloadFlags("python")
	f.fs.Usage = usageDownloadPython
	all := f.fs.Bool("all", false, "对未指定补丁号的版本下载全部历史补丁")
	f.fs.Parse(args)
	common, err := f.resolveCommon()
	if err != nil {
		return err
	}
	opts := client.DownloadPythonOptions{DownloadCommon: common, AllPatches: *all}
	// 版本作为位置参数：每个参数支持逗号分隔多个版本
	for _, v := range f.fs.Args() {
		for _, item := range splitList(v) {
			spec, err := client.ParsePythonSpec(item)
			if err != nil {
				return err
			}
			opts.Pythons = append(opts.Pythons, spec)
		}
	}
	if opts.OutDir == "" {
		opts.OutDir = "downloads"
	}
	client.PkgMirrorUAVersion = Version
	log.Printf("Python 安装包下载，代理: %s", proxyDesc(opts.Proxy))
	return client.RunDownloadPython(opts)
}

// runDownloadPypi 执行 download pypi 子命令（位置参数为 包名==版本 列表）。
//
//	@param args []string 子命令参数（已去掉资源类型）。
//	@return error 选项解析或下载失败的原因。
func runDownloadPypi(args []string) error {
	f := newDownloadFlags("pypi")
	reqFile := f.fs.StringP("r", "r", "", "需求文件路径（每行一个 包名==版本）")
	f.fs.Usage = usageDownloadPypi
	pythons := f.fs.StringP("python", "P", "", "目标 Python 版本，逗号分隔，必填（依赖解析与 wheel 过滤）")
	f.fs.Parse(args)
	common, err := f.resolveCommon()
	if err != nil {
		return err
	}
	opts := client.DownloadPypiOptions{DownloadCommon: common, RequirementsFile: *reqFile, Packages: f.fs.Args()}
	for _, v := range splitList(*pythons) {
		spec, err := client.ParsePythonSpec(v)
		if err != nil {
			return err
		}
		opts.Pythons = append(opts.Pythons, spec)
	}
	if opts.OutDir == "" {
		opts.OutDir = "downloads"
	}
	client.PkgMirrorUAVersion = Version
	// 打印目标 Python 版本，让 --python 的接收与作用可被直接观察
	var pythonDesc []string
	for _, spec := range opts.Pythons {
		pythonDesc = append(pythonDesc, spec.String())
	}
	log.Printf("PyPI 索引: %s，目标 Python: %s，代理: %s",
		opts.IndexURL, strings.Join(pythonDesc, ","), proxyDesc(opts.Proxy))
	return client.RunDownloadPypi(opts)
}

// runUpload 执行上传子命令。
//
//	@param args []string 子命令参数（已去掉子命令名）。
//	@return error 选项解析或上传失败的原因。
func runUpload(args []string) error {
	fs := flag.NewFlagSet("upload", flag.ExitOnError)
	fs.Usage = usageUpload
	serverURL := fs.StringP("server", "s", "", "服务端地址")
	user := fs.String("user", "", "Basic auth 用户名")
	pass := fs.String("pass", "", "Basic auth 密码")
	fs.Parse(args)
	if fs.NArg() > 1 {
		return fmt.Errorf("只能指定一个目录参数；或加 -h 查看完整说明")
	}
	if *serverURL == "" {
		return fmt.Errorf("必须用 --server 指定服务端地址，如 http://user:pass@host:port")
	}
	// 目录缺省时使用 download 的默认产出目录；目录或其清单不存在都会在读取时报错
	dir := fs.Arg(0)
	if dir == "" {
		dir = "downloads"
	}
	return client.RunUpload(client.UploadOptions{
		Dir:    dir,
		Server: *serverURL,
		User:   *user,
		Pass:   *pass,
	})
}

// runDelete 执行删除子命令：解析类型与目标后交由客户端执行。
//
//	@param args []string 子命令参数（首项为镜像类型）。
//	@return error 选项解析或删除失败的原因。
func runDelete(args []string) error {
	if len(args) == 0 {
		usageDelete()
		return fmt.Errorf("请指定删除类型：pypi、npm、gomod、python、node 或 golang")
	}
	typ := args[0]
	if typ == "-h" || typ == "--help" || typ == "help" {
		usageDelete()
		return nil
	}
	switch typ {
	case "pypi", "npm", "gomod", "python", "node", "golang":
	default:
		return fmt.Errorf("未知的删除类型 %q（应为 pypi、npm、gomod、python、node 或 golang）", typ)
	}
	fs := flag.NewFlagSet("delete "+typ, flag.ExitOnError)
	fs.Usage = usageDelete
	serverURL := fs.StringP("server", "s", "", "服务端地址，如 http://user:pass@host:port")
	user := fs.String("user", "", "Basic auth 用户名")
	pass := fs.String("pass", "", "Basic auth 密码")
	deps := fs.Bool("deps", false, "级联删除依赖项（仅 pypi/npm/gomod）")
	yes := fs.BoolP("yes", "y", false, "跳过确认直接删除")
	fs.Parse(args[1:])
	if fs.NArg() != 1 {
		return fmt.Errorf("请指定一个删除目标（包名 / 模块路径 / 版本）；或加 -h 查看完整说明")
	}
	if *serverURL == "" {
		return fmt.Errorf("必须用 --server 指定服务端地址，如 http://user:pass@host:port")
	}
	if *deps && (typ == "python" || typ == "node" || typ == "golang") {
		return fmt.Errorf("%s 安装包无依赖概念，不支持 --deps", typ)
	}
	return client.RunDelete(client.DeleteOptions{
		Type:   typ,
		Name:   fs.Arg(0),
		Deps:   *deps,
		Yes:    *yes,
		Server: *serverURL,
		User:   *user,
		Pass:   *pass,
	})
}

// proxyDesc 描述实际生效的代理，用于启动日志。
//
//	@param proxy string 已解析的代理地址。
//	@return string 代理地址；空串时描述环境变量回退行为。
func proxyDesc(proxy string) string {
	if proxy != "" {
		return proxy
	}
	if os.Getenv("HTTPS_PROXY") != "" || os.Getenv("https_proxy") != "" ||
		os.Getenv("HTTP_PROXY") != "" || os.Getenv("http_proxy") != "" {
		return "沿用 HTTP_PROXY/HTTPS_PROXY 环境变量"
	}
	return "直连"
}

// firstNonEmpty 返回第一个非空字符串，全空返回空串。
//
//	@param vals ...string 候选值，按优先级从高到低。
//	@return string 选中的值。
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// splitList 拆分逗号分隔的列表参数，去除空白项。
//
//	@param s string 原始参数值。
//	@return []string 拆分结果，空参数返回空切片。
func splitList(s string) []string {
	var out []string
	for _, item := range strings.Split(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}
