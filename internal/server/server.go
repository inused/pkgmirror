// Package server 实现镜像服务端：PEP 503 simple 索引、CPython 安装包分发、
// npm registry 协议、Node dist 目录分发、Go 发行归档分发、Go module
// proxy 协议与浏览页面。数据即 root 下的文件目录，无任何索引中间件。
package server

import (
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	"pkgmirror/internal/golang"
	"pkgmirror/internal/gomod"
	"pkgmirror/internal/maven"
	"pkgmirror/internal/node"
	"pkgmirror/internal/npm"
	"pkgmirror/internal/paths"
	"pkgmirror/internal/pypi"
)

// ufuzzyJS 是内嵌的 uFuzzy 库（列表页模糊搜索用），随二进制分发，
// 离线环境不产生外部请求。
//
//go:embed static/ufuzzy.min.js
var ufuzzyJS []byte

// Config 是服务端配置，对应 server.toml。
type Config struct {
	// Listen 是监听地址，默认 ":19999"。
	Listen string `toml:"listen"`
	// BasePath 是对外访问的路径前缀，例如 "/pkgmirror"。
	// 留空或写 "/" 表示不加前缀；配置后所有页面、接口和镜像地址都会挂在该前缀下，
	// 不带前缀的请求返回 404。
	BasePath string `toml:"base_path"`
	// Root 是数据根目录，pypi/、python/、npm/ 与 node/ 的父目录
	// （每个子目录是一种镜像类型，扩展新镜像时平铺新增），默认 "./data"。
	Root string `toml:"root"`
	// Users 是 Basic auth 用户表；空表表示不启用认证（启动时警告）。
	Users map[string]string `toml:"users"`
}

// normalizeBasePath 检查并整理路径前缀格式。
//
// 处理规则：
//   - 空字符串、纯空白或 "/"：整理为空字符串 ""（表示不加前缀）
//   - 其他合法路径：去掉末尾多余的 "/"，例如 "/pkgmirror/" 整理为 "/pkgmirror"
//   - 不以 "/" 开头，或包含空白字符、"?"、"#"、".."：返回错误
//
//	@param p string 配置文件中原始的 base_path 值。
//	@return string 整理后的路径前缀；无前缀时返回 ""。
//	@return error 格式不合法时的具体原因；合法时为 nil。
func normalizeBasePath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" || p == "/" {
		return "", nil
	}
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("base_path %q 必须以 / 开头", p)
	}
	if strings.ContainsAny(p, " \t\r\n?#") || strings.Contains(p, "..") {
		return "", fmt.Errorf("base_path %q 包含非法字符（不能含空格、?、# 或 ..）", p)
	}
	p = strings.TrimRight(p, "/")
	if p == "" {
		return "", nil // 全由 "/" 组成（如 "///"）视作根路径，按无前缀处理
	}
	return p, nil
}

// LoadConfig 读取并解析配置文件，并把 Root 归一化为绝对路径。
//
// Root 的相对路径相对**配置文件所在目录**解析（配置在哪，数据跟在哪，
// 便携目录整体拷贝即迁移）；无配置文件时相对二进制目录。文件不存在时
// 不视为错误，返回内置默认值（由调用方决定是否警告）。
//
//	@param path string 配置文件路径，空串视为无配置文件。
//	@return Config 解析出的配置，Root 恒为绝对路径。
//	@return error 文件存在但 TOML 解析失败，或 Root 解析后为空时的错误。
func LoadConfig(path string) (Config, error) {
	cfg := Config{Listen: ":19999", Root: "./data", Users: map[string]string{}}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cfg.Root = absRoot("./data", paths.ExeDir())
			return cfg, nil
		}
		return cfg, err
	}
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("解析 %s 失败: %w", path, err)
	}
	if strings.TrimSpace(cfg.Root) == "" {
		return cfg, fmt.Errorf("配置 %s 的 root 不能为空", path)
	}
	basePath, err := normalizeBasePath(cfg.BasePath)
	if err != nil {
		return cfg, fmt.Errorf("配置 %s 的 %w", path, err)
	}
	cfg.BasePath = basePath
	cfg.Root = absRoot(cfg.Root, filepath.Dir(path))
	return cfg, nil
}

// absRoot 把相对 root 解析为基于 base 的绝对路径；已是绝对路径时原样返回。
//
//	@param root string 配置中的 root 值。
//	@param base string 相对路径的基准目录（配置文件或二进制所在目录）。
//	@return string 绝对路径。
func absRoot(root, base string) string {
	if filepath.IsAbs(root) {
		return root
	}
	abs, err := filepath.Abs(filepath.Join(base, root))
	if err != nil {
		return root
	}
	return abs
}

// nameRe 规范化后的包名白名单（PEP 503 规范名只会包含小写字母数字与 - _ .）。
var nameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]*[a-z0-9])?$`)

// fileRe 发行文件与安装包文件名白名单（wheel/sdist/cpython 构建包均在此集合内）。
var fileRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)

// tagRe 是 python-build-standalone 构建标签（8 位日期）。
var tagRe = regexp.MustCompile(`^[0-9]{8}$`)

// nodeVerRe 是 node 镜像的版本目录名（与官方 nodejs.org/dist 目录一致，v 前缀三段版本）。
var nodeVerRe = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)

// Server 持有服务端配置并实现全部路由。
type Server struct {
	cfg Config
}

// New 创建服务端。构造后调用 Handler 获取可挂载的 http.Handler。
//
//	@param cfg Config 已解析的配置。
//	@return *Server 服务端实例。
func New(cfg Config) *Server {
	if bp, err := normalizeBasePath(cfg.BasePath); err == nil {
		cfg.BasePath = bp
	}
	return &Server{cfg: cfg}
}

// Handler 组装全部路由并套上 Basic auth 中间件。
//
// URL 空间按用途分两层：/mirror/* 只返回机器数据（协议响应与文件），
// /browse/* 只返回人用 HTML 页面（布局见 docs/路由设计.md）。裸
// /mirror/{类型} 无尾斜杠时由 ServeMux 301 到带斜杠形式。
//
//	@return http.Handler 完整的 HTTP 处理器。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleRoot)
	mux.HandleFunc("/mirror/simple/", s.handleSimple)
	mux.HandleFunc("/mirror/pypi/", s.handlePypiFiles)
	mux.HandleFunc("/mirror/python/", s.handlePython)
	mux.HandleFunc("/mirror/npm/", s.handleNpm)
	mux.HandleFunc("/mirror/node/", s.handleNode)
	mux.HandleFunc("/mirror/golang/", s.handleGolang)
	mux.HandleFunc("/mirror/goproxy/", s.handleGoProxy)
	mux.HandleFunc("/mirror/jdk/", s.handleJDK)
	mux.HandleFunc("/mirror/maven/", s.handleMaven)
	mux.HandleFunc("/browse", s.handleBrowse)
	mux.HandleFunc("/browse/", s.handleBrowse)
	mux.HandleFunc("/upload", s.handleUploadPage)
	mux.HandleFunc("/api/upload", s.handleUploadAPI)
	mux.HandleFunc("/api/delete", s.handleDeleteAPI)
	// 精确路径注册：直接输出内嵌字节，不挂 FileServer，无目录遍历面
	mux.HandleFunc("/static/ufuzzy.min.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Write(ufuzzyJS)
	})
	var h http.Handler = mux
	if s.cfg.BasePath != "" {
		h = s.withBasePath(mux)
	}
	return s.basicAuth(h)
}

// withBasePath 按 s.cfg.BasePath 拦截并分发请求，仅在 BasePath 非空时启用。
//
// 三种请求路径的处理结果：
//   - 路径恰等于 BasePath（如 /pkgmirror）：301 重定向到 BasePath + "/"（保留查询参数）
//   - 路径以 BasePath + "/" 开头：去掉前缀后交给 next，并修正内部 3xx 响应的 Location 头
//   - 其他不带前缀的路径：返回 404
//
//	@param next http.Handler 内部无前缀路由处理器。
//	@return http.Handler 带路径前缀检查的处理器。
func (s *Server) withBasePath(next http.Handler) http.Handler {
	prefix := s.cfg.BasePath
	stripped := http.StripPrefix(prefix, next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == prefix {
			target := prefix + "/"
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, target, http.StatusMovedPermanently)
			return
		}
		if !strings.HasPrefix(r.URL.Path, prefix+"/") {
			http.NotFound(w, r)
			return
		}
		stripped.ServeHTTP(&prefixRedirectWriter{ResponseWriter: w, basePath: prefix}, r)
	})
}

// prefixRedirectWriter 包装 http.ResponseWriter，用来修正内部 ServeMux 自动发出的
// 3xx 重定向（例如访问 /pkgmirror/mirror/simple 时，内部 mux 会发出指向 /mirror/simple/
// 的 301，这里在写出响应头前把 basePath 补回 Location）。
type prefixRedirectWriter struct {
	http.ResponseWriter
	basePath string
}

// WriteHeader 在写出 3xx 状态码前，把以 "/" 开头且尚未包含 basePath 的相对 Location
// 补上 basePath；以 "//" 开头的协议相对地址和外部完整地址原样保留。
//
//	@param code int HTTP 响应状态码。
func (w *prefixRedirectWriter) WriteHeader(code int) {
	if code >= 300 && code < 400 {
		if loc := w.Header().Get("Location"); strings.HasPrefix(loc, "/") && !strings.HasPrefix(loc, "//") {
			if loc != w.basePath && !strings.HasPrefix(loc, w.basePath+"/") {
				w.Header().Set("Location", w.basePath+loc)
			}
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

// requestScheme 判断客户端访问本服务使用的协议（"http" 或 "https"）。
//
// 判断顺序：
//   - X-Forwarded-Proto 请求头首段为 "http" 或 "https"（忽略大小写和空格）：直接采用；其他值忽略
//   - 当前连接启用了 TLS（r.TLS != nil）：返回 "https"
//   - 其余情况：返回 "http"
//
//	@param r *http.Request 当前 HTTP 请求。
//	@return string "http" 或 "https"。
func requestScheme(r *http.Request) string {
	if proto, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ","); proto != "" {
		switch strings.ToLower(strings.TrimSpace(proto)) {
		case "https":
			return "https"
		case "http":
			return "http"
		}
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

// clientIP 返回请求来源 IP，供访问与上传日志排障使用。
//
// 依次取 X-Forwarded-For 首段（反代追加链最左的原始客户端）、X-Real-IP、
// RemoteAddr 主机部分。两个转发头均可被直连客户端伪造，仅在直连或可信
// 反代部署下准确；只用于排障定位，不作访问控制依据。
//
//	@param r *http.Request 当前请求。
//	@return string 来源 IP；RemoteAddr 无端口可解析时返回其原文。
func clientIP(r *http.Request) string {
	if ip, _, _ := strings.Cut(r.Header.Get("X-Forwarded-For"), ","); strings.TrimSpace(ip) != "" {
		return strings.TrimSpace(ip)
	}
	if ip := strings.TrimSpace(r.Header.Get("X-Real-IP")); ip != "" {
		return ip
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// logAccess 记录文件下载成功与 404 缺失的访问日志，一行一条便于 grep。
//
// 浏览页、simple 索引与 packument 协议请求不调用本函数：pip/npm 正常
// 安装高频拉取这些资源，记录会刷屏且信息量低，下载与缺失日志足以定位
// "谁在要什么、缺什么"。
//
//	@param r *http.Request 当前请求（取来源 IP、方法与路径）。
//	@param event string 事件类型："下载" 或 "缺失"。
//	@param status int HTTP 状态码。
//	@param size int64 响应文件字节数；无文件体时为 0。
func logAccess(r *http.Request, event string, status int, size int64) {
	log.Printf("%s ip=%s %s %s %d %s", event, clientIP(r), r.Method, r.URL.EscapedPath(), status, humanSize(size))
}

// ListenAndServe 启动 HTTP 服务，阻塞直至出错。
//
//	@return error 监听或服务过程中的错误。
func (s *Server) ListenAndServe() error {
	for _, d := range []string{filepath.Join(s.cfg.Root, "pypi"), filepath.Join(s.cfg.Root, "python"), filepath.Join(s.cfg.Root, "npm"), filepath.Join(s.cfg.Root, "node"), filepath.Join(s.cfg.Root, "golang"), filepath.Join(s.cfg.Root, "gomod"), filepath.Join(s.cfg.Root, "jdk"), filepath.Join(s.cfg.Root, "maven")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return fmt.Errorf("创建数据目录 %s 失败: %w", d, err)
		}
	}
	if s.cfg.BasePath != "" {
		log.Printf("pkgmirror 服务端启动 监听=%s 路径前缀=%s 数据目录=%s 认证=%s", s.cfg.Listen, s.cfg.BasePath, s.cfg.Root, authDesc(s.cfg.Users))
	} else {
		log.Printf("pkgmirror 服务端启动 监听=%s 数据目录=%s 认证=%s", s.cfg.Listen, s.cfg.Root, authDesc(s.cfg.Users))
	}
	return http.ListenAndServe(s.cfg.Listen, s.Handler())
}

// authDesc 描述认证状态，用于启动日志。
func authDesc(users map[string]string) string {
	if len(users) == 0 {
		return "未启用（警告：任何人可访问和上传）"
	}
	return fmt.Sprintf("已启用（%d 个用户）", len(users))
}

// basicAuth 是全站 Basic auth 中间件；Users 为空时直接放行。
func (s *Server) basicAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(s.cfg.Users) > 0 {
			user, pass, ok := r.BasicAuth()
			// 无论用户是否存在都执行一次比较，避免按响应时间探测用户名
			expected, known := s.cfg.Users[user]
			if !known {
				expected = "pkgmirror-timing-equalizer"
			}
			if !ok || subtle.ConstantTimeCompare([]byte(pass), []byte(expected)) != 1 || !known {
				w.Header().Set("WWW-Authenticate", `Basic realm="pkgmirror"`)
				http.Error(w, "未授权", http.StatusUnauthorized)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// handleRoot 渲染首页。
func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	pkgs, _ := s.listPackages()
	tags, _ := s.listPythonTags()
	npmPkgs, _ := s.listNpmPackages()
	nodeVers, _ := s.listNodeVersions()
	goVers, _ := s.listGolangVersions()
	goMods, _ := s.listGoModules()
	jdkFiles, _ := s.listJDKFiles()
	mavenArts, _ := s.listMavenArtifacts()
	// Host 取请求头，页面用它生成可直接复制的接入地址
	s.render(w, r, indexTpl, map[string]any{"Packages": len(pkgs), "Tags": len(tags), "NpmPackages": len(npmPkgs), "NodeVersions": len(nodeVers), "GoVersions": len(goVers), "GoModules": len(goMods), "JDKFiles": len(jdkFiles), "MavenArtifacts": len(mavenArts), "Host": r.Host})
}

// handleSimpleRoot 渲染 PEP 503 根索引（全部包名 anchor 列表）。
func (s *Server) handleSimpleRoot(w http.ResponseWriter, r *http.Request) {
	pkgs, err := s.listPackages()
	if err != nil {
		http.Error(w, "读取包目录失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	var b strings.Builder
	b.WriteString("<!DOCTYPE html>\n<html><head><meta name=\"pypi:repository-version\" content=\"1.0\"><title>Simple index</title></head><body>\n")
	for _, name := range pkgs {
		fmt.Fprintf(&b, "<a href=\"%s/mirror/simple/%s/\">%s</a><br/>\n", s.cfg.BasePath, name, name)
	}
	b.WriteString("</body></html>\n")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	io.WriteString(w, b.String())
}

// handleSimple 渲染单个包的 PEP 503 文件页，href 指向 /mirror/pypi/ 并带 #sha256= 片段。
func (s *Server) handleSimple(w http.ResponseWriter, r *http.Request) {
	// /mirror/simple/ 裸根渲染全部包名索引（无尾斜杠形式经 mux 301 到这里）
	if r.URL.Path == "/mirror/simple/" {
		s.handleSimpleRoot(w, r)
		return
	}
	name := pypi.NormalizeName(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/mirror/simple/"), "/"))
	if !nameRe.MatchString(name) {
		http.NotFound(w, r)
		return
	}
	files, err := s.listDistFiles(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<!DOCTYPE html>\n<html><head><meta name=\"pypi:repository-version\" content=\"1.0\"><title>Links for %s</title></head><body>\n<h1>Links for %s</h1>\n", name, name)
	for _, f := range files {
		fmt.Fprintf(&b, "<a href=\"%s/mirror/pypi/%s/%s#sha256=%s\">%s</a><br/>\n", s.cfg.BasePath, name, f.Name, f.SHA256, f.Name)
	}
	b.WriteString("</body></html>\n")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	io.WriteString(w, b.String())
}

// distFile 是包目录下的一个发行文件及其 sha256。
// 字段需导出：浏览页模板（html/template）无法访问未导出字段。
type distFile struct {
	Name   string
	SHA256 string
	Size   int64
}

// listDistFiles 列出某包目录下全部发行文件（跳过 .sha256 缓存与 .part 临时文件）。
//
//	@param name string PEP 503 规范包名。
//	@return []distFile 按文件名排序的文件列表，sha256 经缓存或现场计算。
//	@return error 目录不存在或读取失败时的错误。
func (s *Server) listDistFiles(name string) ([]distFile, error) {
	dir := filepath.Join(s.cfg.Root, "pypi", name)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []distFile
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), ".sha256") || strings.HasPrefix(e.Name(), ".part-") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		sum, err := s.fileSHA256(path)
		if err != nil {
			return nil, err
		}
		info, err := e.Info()
		if err != nil {
			return nil, err
		}
		files = append(files, distFile{Name: e.Name(), SHA256: sum, Size: info.Size()})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	return files, nil
}

// fileSHA256 返回文件的 sha256（十六进制小写）。
//
// 优先读同名 .sha256 缓存文件；无缓存时现场计算并 best-effort 写回缓存，
// 缓存写失败只影响下次重复计算，不影响返回值。缓存文件的用途是让 simple
// 页面不必每次请求都重算大文件哈希；手工放入的文件首次访问时自动补缓存。
//
//	@param path string 文件绝对或相对路径。
//	@return string sha256 十六进制小写。
//	@return error 文件读取失败时的错误。
func (s *Server) fileSHA256(path string) (string, error) {
	if b, err := os.ReadFile(path + ".sha256"); err == nil {
		if sum := strings.TrimSpace(string(b)); sum != "" {
			return sum, nil
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	_ = os.WriteFile(path+".sha256", []byte(sum+"\n"), 0o644)
	return sum, nil
}

// listPackages 列出 pypi/ 下全部规范包名。
//
//	@return []string 排序后的包名列表。
//	@return error 目录读取失败时的错误。
func (s *Server) listPackages() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(s.cfg.Root, "pypi"))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() && nameRe.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// listPythonTags 列出 python/ 下全部构建标签。
//
//	@return []string 排序后的标签列表。
//	@return error 目录读取失败时的错误。
func (s *Server) listPythonTags() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(s.cfg.Root, "python"))
	if err != nil {
		return nil, err
	}
	var tags []string
	for _, e := range entries {
		if e.IsDir() && tagRe.MatchString(e.Name()) {
			tags = append(tags, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(tags)))
	return tags, nil
}

// handlePypiFiles 提供 PyPI 包文件下载。包名与文件名走白名单校验，天然无路径穿越。
// 下载与缺失均记录访问日志。
func (s *Server) handlePypiFiles(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/mirror/pypi/")
	name, filename, ok := strings.Cut(rest, "/")
	if !ok || !nameRe.MatchString(name) || !fileRe.MatchString(filename) {
		logAccess(r, "缺失", http.StatusNotFound, 0)
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(s.cfg.Root, "pypi", name, filename)
	info, err := os.Stat(path)
	if err != nil {
		logAccess(r, "缺失", http.StatusNotFound, 0)
		http.NotFound(w, r)
		return
	}
	logAccess(r, "下载", http.StatusOK, info.Size())
	http.ServeFile(w, r, path)
}

// handlePython 提供安装包文件下载（/mirror/python/{tag}/{file}）。
//
// 裸根与仅到 tag 层的目录 URL 无内容（人用列表页在 /browse/python/），
// 一律 404。文件不存在时返回 404 状态码 + HTML 提示页，提示先在外网
// 补下载再上传。
func (s *Server) handlePython(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/mirror/python/"), "/")
	tag, filename, hasFile := strings.Cut(rest, "/")
	if !hasFile {
		http.NotFound(w, r)
		return
	}
	if !tagRe.MatchString(tag) {
		logAccess(r, "缺失", http.StatusNotFound, 0)
		http.NotFound(w, r)
		return
	}
	if !fileRe.MatchString(filename) {
		logAccess(r, "缺失", http.StatusNotFound, 0)
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(s.cfg.Root, "python", tag, filename)
	info, err := os.Stat(path)
	if err != nil {
		logAccess(r, "缺失", http.StatusNotFound, 0)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		s.renderBody(w, r, python404Tpl, map[string]any{"Path": r.URL.Path})
		return
	}
	logAccess(r, "下载", http.StatusOK, info.Size())
	http.ServeFile(w, r, path)
}

// pythonVersionOf 从 python-build-standalone 文件名提取 Python 版本。
//
// 文件名形如 cpython-3.12.15+20261021-aarch64-apple-darwin-install_only.tar.gz，
// 版本取第二段并去掉 +构建号 部分；无法识别时返回空串。
//
//	@param filename string 安装包文件名。
//	@return string 三段版本号（如 3.12.15）；无法解析时为空串。
func pythonVersionOf(filename string) string {
	parts := strings.SplitN(filename, "-", 3)
	if len(parts) < 2 || parts[0] != "cpython" {
		return ""
	}
	ver, _, _ := strings.Cut(parts[1], "+")
	return ver
}

// handlePythonBrowse 渲染安装包列表页（全部 tag 平铺）。
func (s *Server) handlePythonBrowse(w http.ResponseWriter, r *http.Request) {
	type row struct {
		Tag      string
		Version  string
		Filename string
		Size     int64
	}
	var rows []row
	tags, err := s.listPythonTags()
	if err == nil {
		for _, tag := range tags {
			entries, err := os.ReadDir(filepath.Join(s.cfg.Root, "python", tag))
			if err != nil {
				continue
			}
			for _, e := range entries {
				if e.IsDir() || strings.HasSuffix(e.Name(), ".sha256") {
					continue
				}
				info, err := e.Info()
				if err != nil {
					continue
				}
				rows = append(rows, row{Tag: tag, Version: pythonVersionOf(e.Name()), Filename: e.Name(), Size: info.Size()})
			}
		}
	}
	s.render(w, r, pythonTpl, map[string]any{"Rows": rows, "Host": r.Host, "Msg": r.URL.Query().Get("msg")})
}

// handleNode 提供 Node 发行版分发：/mirror/node/{vX.Y.Z}/{file} 为文件
// 下载（含 SHASUMS256.txt），裸根与版本目录层 404（人用列表页在
// /browse/node/）。
//
// 目录布局与官方 nodejs.org/dist 一致，nvm/nvm-windows/n/mise 等版本管理器
// 把镜像变量指向 /mirror/node 即可直接安装。文件不存在时返回 404 + HTML 提示页。
func (s *Server) handleNode(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/mirror/node/"), "/")
	if rest == "" || !strings.Contains(rest, "/") {
		// 裸根与版本目录层无内容（人用列表页在 /browse/node/）
		http.NotFound(w, r)
		return
	}
	version, filename, _ := strings.Cut(rest, "/")
	if !nodeVerRe.MatchString(version) || !fileRe.MatchString(filename) {
		logAccess(r, "缺失", http.StatusNotFound, 0)
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(s.cfg.Root, "node", version, filename)
	info, err := os.Stat(path)
	if err != nil {
		logAccess(r, "缺失", http.StatusNotFound, 0)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		s.renderBody(w, r, node404Tpl, map[string]any{"Path": r.URL.Path})
		return
	}
	logAccess(r, "下载", http.StatusOK, info.Size())
	http.ServeFile(w, r, path)
}

// listNodeVersions 列出 node/ 下全部版本目录（按 semver 降序）。
//
//	@return []string 版本目录名列表。
//	@return error 目录读取失败时的错误。
func (s *Server) listNodeVersions() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(s.cfg.Root, "node"))
	if err != nil {
		return nil, err
	}
	var vers []string
	for _, e := range entries {
		if e.IsDir() && nodeVerRe.MatchString(e.Name()) {
			vers = append(vers, e.Name())
		}
	}
	sort.Slice(vers, func(i, j int) bool { return node.CompareVersion(vers[i], vers[j]) > 0 })
	return vers, nil
}

// handleNodeBrowse 渲染 Node 安装包浏览页（全部版本平铺）。
func (s *Server) handleNodeBrowse(w http.ResponseWriter, r *http.Request) {
	type row struct {
		Version  string
		Filename string
		Size     int64
	}
	var rows []row
	vers, err := s.listNodeVersions()
	if err == nil {
		for _, ver := range vers {
			entries, err := os.ReadDir(filepath.Join(s.cfg.Root, "node", ver))
			if err != nil {
				continue
			}
			for _, e := range entries {
				if e.IsDir() || strings.HasSuffix(e.Name(), ".sha256") {
					continue
				}
				info, err := e.Info()
				if err != nil {
					continue
				}
				rows = append(rows, row{Version: ver, Filename: e.Name(), Size: info.Size()})
			}
		}
	}
	s.render(w, r, nodeTpl, map[string]any{"Rows": rows, "Host": r.Host, "Msg": r.URL.Query().Get("msg")})
}

// handleGolang 提供 Go 发行归档分发：/mirror/golang/{file} 为归档下载，
// 裸根 404（人用列表页在 /browse/golang/）。目录布局与官方
// dl.google.com/go 一致（全部文件平铺在根下），mise / asdf-golang 等
// 版本管理器把镜像变量指向 /mirror/golang 即可直接安装。
// 文件不存在时返回 404 + HTML 提示页；伴随的 .sha256 缓存文件同路由直接
// 可得（mise 校验依赖它，格式与官方一致）。
func (s *Server) handleGolang(w http.ResponseWriter, r *http.Request) {
	filename := strings.Trim(strings.TrimPrefix(r.URL.Path, "/mirror/golang/"), "/")
	if filename == "" {
		http.NotFound(w, r)
		return
	}
	if !fileRe.MatchString(filename) {
		logAccess(r, "缺失", http.StatusNotFound, 0)
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(s.cfg.Root, "golang", filename)
	info, err := os.Stat(path)
	if err != nil {
		logAccess(r, "缺失", http.StatusNotFound, 0)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		s.renderBody(w, r, golang404Tpl, map[string]any{"Path": r.URL.Path})
		return
	}
	logAccess(r, "下载", http.StatusOK, info.Size())
	http.ServeFile(w, r, path)
}

// listGolangVersions 列出 golang/ 下归档覆盖的版本集合（按 semver 降序）。
//
//	@return []string 版本号列表（如 go1.23.4）。
//	@return error 目录读取失败时的错误。
func (s *Server) listGolangVersions() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(s.cfg.Root, "golang"))
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var vers []string
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), ".sha256") || strings.HasPrefix(e.Name(), ".part-") {
			continue
		}
		v := golang.VersionOf(e.Name())
		if v != "" && !seen[v] {
			seen[v] = true
			vers = append(vers, v)
		}
	}
	sort.Slice(vers, func(i, j int) bool { return golang.CompareVersion(vers[i], vers[j]) > 0 })
	return vers, nil
}

// handleGolangBrowse 渲染 Go 安装包浏览页（全部文件按版本分组平铺）。
func (s *Server) handleGolangBrowse(w http.ResponseWriter, r *http.Request) {
	type row struct {
		Version  string
		Filename string
		Size     int64
	}
	var rows []row
	entries, err := os.ReadDir(filepath.Join(s.cfg.Root, "golang"))
	if err == nil {
		for _, e := range entries {
			if e.IsDir() || strings.HasSuffix(e.Name(), ".sha256") || strings.HasPrefix(e.Name(), ".part-") {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			rows = append(rows, row{Version: golang.VersionOf(e.Name()), Filename: e.Name(), Size: info.Size()})
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if c := golang.CompareVersion(rows[i].Version, rows[j].Version); c != 0 {
			return c > 0
		}
		return rows[i].Filename < rows[j].Filename
	})
	s.render(w, r, golangTpl, map[string]any{"Rows": rows, "Host": r.Host, "Msg": r.URL.Query().Get("msg")})
}

// goProxyNotFound 返回 404 + HTML 提示页，引导外网补下载。
// module proxy 协议只按状态码判断（404/410 触发回退或报错），body 供人工排障。
func (s *Server) goProxyNotFound(w http.ResponseWriter, r *http.Request) {
	logAccess(r, "缺失", http.StatusNotFound, 0)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	s.renderBody(w, r, gomod404Tpl, map[string]any{"Path": r.URL.Path})
}

// handleGoProxy 提供 module proxy 协议子集（经现有 Basic auth 中间件）：
//
//	GET /mirror/goproxy/{模块}/@v/{版本}.{mod|zip|info}  静态文件
//	GET /mirror/goproxy/{模块}/@v/list                   目录扫描合成
//	GET /mirror/goproxy/{模块}/@latest                   最大版本的 info 合成
//
// 路径解析用 EscapedPath + PathUnescape（npm 的 %2F 同款手法）还原模块
// 路径，再做 !x 大写解码；模块路径白名单校验防穿越。其余形式（含模块根
// 与 /sumdb/ 转发探测）一律 404：协议未定义根端点，sumdb 探测得 404 后
// go 命令自行直连或按 GOSUMDB=off 跳过。
func (s *Server) handleGoProxy(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.EscapedPath(), "/mirror/goproxy/"), "/")
	if rest == "" {
		s.goProxyNotFound(w, r)
		return
	}
	switch {
	case strings.HasSuffix(rest, "/@v/list"):
		mod, err := decodeGoModule(strings.TrimSuffix(rest, "/@v/list"))
		if err != nil {
			s.goProxyNotFound(w, r)
			return
		}
		s.serveGoModList(w, r, mod)
	case strings.HasSuffix(rest, "/@latest"):
		mod, err := decodeGoModule(strings.TrimSuffix(rest, "/@latest"))
		if err != nil {
			s.goProxyNotFound(w, r)
			return
		}
		s.serveGoModLatest(w, r, mod)
	default:
		i := strings.LastIndex(rest, "/@v/")
		if i < 0 {
			s.goProxyNotFound(w, r)
			return
		}
		mod, err := decodeGoModule(rest[:i])
		if err != nil {
			s.goProxyNotFound(w, r)
			return
		}
		file := rest[i+len("/@v/"):]
		if !gomod.FileRe.MatchString(file) {
			s.goProxyNotFound(w, r)
			return
		}
		path := filepath.Join(s.cfg.Root, "gomod", filepath.FromSlash(mod), "@v", file)
		info, err := os.Stat(path)
		if err != nil {
			s.goProxyNotFound(w, r)
			return
		}
		logAccess(r, "下载", http.StatusOK, info.Size())
		http.ServeFile(w, r, path)
	}
}

// decodeGoModule 把代理路径中的模块段还原为原始模块路径。
//
// 依次执行 %XX 解码与 !x 大写解码，再做白名单校验；任一步失败即报错
// （调用方按 404 处理，模块名是路径的一部分而非用户输入数据）。
//
//	@param escaped string 代理路径中的模块段（! 转义、可能含 %XX）。
//	@return string 原始模块路径。
//	@return error 解码失败或路径非法时的错误。
func decodeGoModule(escaped string) (string, error) {
	unescaped, err := url.PathUnescape(escaped)
	if err != nil {
		return "", err
	}
	mod, err := gomod.UnescapeModulePath(unescaped)
	if err != nil {
		return "", err
	}
	if !gomod.ValidModulePath(mod) {
		return "", fmt.Errorf("模块路径非法: %q", mod)
	}
	return mod, nil
}

// listGoModVersions 列出模块已镜像的版本集合（semver 降序）。
//
// @v 目录下的 .mod/.zip/.info 文件名取版本并集；目录不存在返回空。
//
//	@param mod string 原始模块路径。
//	@return []string 版本串列表。
//	@return error 目录读取失败时的错误。
func (s *Server) listGoModVersions(mod string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(s.cfg.Root, "gomod", filepath.FromSlash(mod), "@v"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	seen := map[string]bool{}
	var vers []string
	for _, e := range entries {
		name := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(e.Name(), ".mod"), ".zip"), ".info")
		if name == e.Name() || seen[name] {
			continue
		}
		seen[name] = true
		vers = append(vers, name)
	}
	sort.Slice(vers, func(i, j int) bool { return gomod.CompareVersion(vers[i], vers[j]) > 0 })
	return vers, nil
}

// serveGoModList 合成 @v/list 响应：每行一个版本，降序。
//
//	@param w http.ResponseWriter 响应写入器。
//	@param r *http.Request 请求。
//	@param mod string 原始模块路径。
func (s *Server) serveGoModList(w http.ResponseWriter, r *http.Request, mod string) {
	vers, err := s.listGoModVersions(mod)
	if err != nil || len(vers) == 0 {
		s.goProxyNotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	for _, v := range vers {
		fmt.Fprintln(w, v)
	}
}

// serveGoModLatest 合成 @latest 响应：返回最大版本的 info。
//
// info 文件缺失时用版本号合成最小 JSON（Time 仅展示用，可省）。
//
//	@param w http.ResponseWriter 响应写入器。
//	@param r *http.Request 请求。
//	@param mod string 原始模块路径。
func (s *Server) serveGoModLatest(w http.ResponseWriter, r *http.Request, mod string) {
	vers, err := s.listGoModVersions(mod)
	if err != nil || len(vers) == 0 {
		s.goProxyNotFound(w, r)
		return
	}
	latest := gomod.Latest(vers)
	infoPath := filepath.Join(s.cfg.Root, "gomod", filepath.FromSlash(mod), "@v", latest+".info")
	body, err := os.ReadFile(infoPath)
	if err != nil {
		// info 缺失兜底：Version 必填、Time 可缺（go 命令仅展示用）
		body = []byte(fmt.Sprintf(`{"Version":%q}`, latest))
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(body)
}

// goModRow 是 Go 模块浏览页与首页统计的一行数据。
type goModRow struct {
	Name  string
	Count int
	Size  int64
}

// listGoModules 递归列出 gomod/ 下全部模块（含 @v 子目录的目录即模块）及
// 文件统计。
//
// 模块路径是任意深度的斜杠分隔串，存储为嵌套目录，只能递归发现；跳过
// .sha256 缓存与 .part 临时文件。规模为百级模块时递归开销毫秒级。
//
//	@return []goModRow 按模块路径排序的列表。
//	@return error gomod/ 目录读取失败时的错误。
func (s *Server) listGoModules() ([]goModRow, error) {
	var rows []goModRow
	base := filepath.Join(s.cfg.Root, "gomod")
	var walk func(dir string)
	walk = func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		row := goModRow{}
		hasV := false
		for _, e := range entries {
			if e.Name() == "@v" && e.IsDir() {
				hasV = true
				subs, err := os.ReadDir(filepath.Join(dir, "@v"))
				if err != nil {
					continue
				}
				for _, se := range subs {
					if se.IsDir() || strings.HasSuffix(se.Name(), ".sha256") || strings.HasPrefix(se.Name(), ".part-") {
						continue
					}
					info, err := se.Info()
					if err != nil {
						continue
					}
					row.Count++
					row.Size += info.Size()
				}
				continue
			}
			if e.IsDir() && e.Name() != "@v" {
				walk(filepath.Join(dir, e.Name()))
			}
		}
		if hasV {
			rel, err := filepath.Rel(base, dir)
			if err == nil {
				row.Name = filepath.ToSlash(rel)
				rows = append(rows, row)
			}
		}
	}
	walk(base)
	sort.Slice(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
	return rows, nil
}

// handleGomodBrowse 渲染 Go 模块浏览列表页。
func (s *Server) handleGomodBrowse(w http.ResponseWriter, r *http.Request) {
	rows, err := s.listGoModules()
	if err != nil {
		http.Error(w, "读取 gomod 目录失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, gomodBrowseTpl, map[string]any{"Rows": rows, "Host": r.Host, "Msg": r.URL.Query().Get("msg")})
}

// handleGomodPkgPage 渲染单个 Go 模块的详情页（@v 文件列表）。
//
//	@param w http.ResponseWriter 响应写入器。
//	@param r *http.Request 请求。
//	@param mod string 原始模块路径；非法或未同步时 404。
func (s *Server) handleGomodPkgPage(w http.ResponseWriter, r *http.Request, mod string) {
	if !gomod.ValidModulePath(mod) {
		http.NotFound(w, r)
		return
	}
	dir := filepath.Join(s.cfg.Root, "gomod", filepath.FromSlash(mod), "@v")
	entries, err := os.ReadDir(dir)
	if err != nil {
		s.goProxyNotFound(w, r)
		return
	}
	type fileRow struct {
		Name string
		Size int64
	}
	var files []fileRow
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), ".sha256") || strings.HasPrefix(e.Name(), ".part-") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, fileRow{Name: e.Name(), Size: info.Size()})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	s.render(w, r, gomodPkgTpl, map[string]any{"Name": mod, "Escaped": gomod.EscapeModulePath(mod), "Files": files})
}

// handleNpm 提供 npm registry 协议：/mirror/npm/{name} 返回 packument
// （tarball 地址重写为本镜像），/mirror/npm/{name}/-/{file} 返回 tarball；
// 裸根 404（人用列表页在 /browse/npm/）。
//
// 必须用 r.URL.EscapedPath() 而非 r.URL.Path：scoped 包名的 / 在请求中
// 编码为 %2F，net/http 解码后 Path 中的 / 会与 tarball 路径的多段结构
// 混淆；EscapedPath 保留 %2F，先按 "/-/" 段切出文件部分，再解码包名。
// 两种请求形式（%2F 编码与裸 /）均兼容。
func (s *Server) handleNpm(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimSuffix(strings.TrimPrefix(r.URL.EscapedPath(), "/mirror/npm/"), "/")
	if rest == "" {
		http.NotFound(w, r)
		return
	}
	rawName, file, isFile := strings.Cut(rest, "/-/")
	name, err := url.PathUnescape(rawName)
	if err != nil || !npm.ValidName(name) {
		logAccess(r, "缺失", http.StatusNotFound, 0)
		http.NotFound(w, r)
		return
	}
	if !isFile {
		s.servePackument(w, r, name)
		return
	}
	if !fileRe.MatchString(file) {
		logAccess(r, "缺失", http.StatusNotFound, 0)
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(s.cfg.Root, "npm", filepath.FromSlash(name), file)
	info, err := os.Stat(path)
	if err != nil {
		s.npmNotFound(w, r)
		return
	}
	logAccess(r, "下载", http.StatusOK, info.Size())
	http.ServeFile(w, r, path)
}

// servePackument 返回包的 packument，按磁盘实际存在的 .tgz 裁剪版本并将 tarball 地址重写为本镜像地址。
//
//	@param w http.ResponseWriter 响应写入器。
//	@param r *http.Request 请求（取 Host 拼镜像地址）。
//	@param name string 完整包名，可含 scope。
func (s *Server) servePackument(w http.ResponseWriter, r *http.Request, name string) {
	pkgDir := filepath.Join(s.cfg.Root, "npm", filepath.FromSlash(name))
	path := filepath.Join(pkgDir, "packument.json")
	body, err := os.ReadFile(path)
	if err != nil {
		s.npmNotFound(w, r)
		return
	}
	available := map[string]bool{}
	if entries, err := os.ReadDir(pkgDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".tgz") {
				available[e.Name()] = true
			}
		}
	}
	// 协议取 X-Forwarded-Proto / TLS，拼上请求 Host 与可选路径前缀
	out, err := npm.RewriteTarballs(body, requestScheme(r)+"://"+r.Host+s.cfg.BasePath, name, available)
	if err != nil {
		// 非法 packument：按原文返回并告警，npm 端会因版本缺失自行报错
		log.Printf("重写 %s 的 packument 失败，按原文返回: %v", name, err)
		out = body
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(out)
}

// npmNotFound 返回 404 状态码 + HTML 提示页，引导外网补下载，
// 并记录缺失日志（packument 与 tarball 的 404 都经由本函数）。
func (s *Server) npmNotFound(w http.ResponseWriter, r *http.Request) {
	logAccess(r, "缺失", http.StatusNotFound, 0)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	s.renderBody(w, r, npm404Tpl, map[string]any{"Path": r.URL.Path})
}

// npmPkgRow 是 npm 浏览页与首页统计的一行包数据。
type npmPkgRow struct {
	Name  string
	Count int
	Size  int64
}

// listNpmPackages 列出 npm/ 下全部包（含 scoped 包）及文件统计。
//
// 目录约定：普通包为 npm/{name}/；scope 目录 npm/@scope/{name}/ 表示
// 包 @scope/name。非目录项与非法包名跳过。
//
//	@return []npmPkgRow 按包名排序的列表。
//	@return error npm/ 目录读取失败时的错误。
func (s *Server) listNpmPackages() ([]npmPkgRow, error) {
	entries, err := os.ReadDir(filepath.Join(s.cfg.Root, "npm"))
	if err != nil {
		return nil, err
	}
	var rows []npmPkgRow
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if strings.HasPrefix(e.Name(), "@") {
			// scope 目录：其下每个子目录是一个包
			subs, err := os.ReadDir(filepath.Join(s.cfg.Root, "npm", e.Name()))
			if err != nil {
				continue
			}
			for _, se := range subs {
				name := e.Name() + "/" + se.Name()
				if !se.IsDir() || !npm.ValidName(name) {
					continue
				}
				rows = append(rows, s.npmPkgRow(name))
			}
			continue
		}
		if !npm.ValidName(e.Name()) {
			continue
		}
		rows = append(rows, s.npmPkgRow(e.Name()))
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
	return rows, nil
}

// npmPkgRow 统计单个包目录的文件数与总大小（跳过 .sha256 缓存与 .part 临时文件）。
//
//	@param name string 完整包名（斜杠分隔，可为 scoped 包）。
//	@return npmPkgRow 包名与统计值；目录不可读时计数为零。
func (s *Server) npmPkgRow(name string) npmPkgRow {
	row := npmPkgRow{Name: name}
	entries, err := os.ReadDir(filepath.Join(s.cfg.Root, "npm", filepath.FromSlash(name)))
	if err != nil {
		return row
	}
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), ".sha256") || strings.HasPrefix(e.Name(), ".part-") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		row.Count++
		row.Size += info.Size()
	}
	return row
}

// handleNpmBrowse 渲染 npm 包浏览列表页。
func (s *Server) handleNpmBrowse(w http.ResponseWriter, r *http.Request) {
	rows, err := s.listNpmPackages()
	if err != nil {
		http.Error(w, "读取 npm 目录失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, npmBrowseTpl, map[string]any{"Rows": rows, "Host": r.Host, "Msg": r.URL.Query().Get("msg")})
}

// handleNpmPkgPage 渲染单个 npm 包的详情页（文件列表与下载链接）。
//
//	@param w http.ResponseWriter 响应写入器。
//	@param r *http.Request 请求。
//	@param name string 完整包名，可含 scope；非法或未同步时 404。
func (s *Server) handleNpmPkgPage(w http.ResponseWriter, r *http.Request, name string) {
	if !npm.ValidName(name) {
		http.NotFound(w, r)
		return
	}
	dir := filepath.Join(s.cfg.Root, "npm", filepath.FromSlash(name))
	entries, err := os.ReadDir(dir)
	if err != nil {
		s.npmNotFound(w, r)
		return
	}
	var files []distFile
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), ".sha256") || strings.HasPrefix(e.Name(), ".part-") {
			continue
		}
		sum, err := s.fileSHA256(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, distFile{Name: e.Name(), SHA256: sum, Size: info.Size()})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	s.render(w, r, npmPkgTpl, map[string]any{"Name": name, "Files": files})
}

// handleBrowse 渲染人用的浏览页。
//
// /browse/{类型}/ 为列表页：pypi、npm、gomod 为包与模块，python、node、
// golang 为安装包；/browse/pypi/{name}/ 与 /browse/npm/{name}/ 为包详情，
// /browse/gomod/{模块}/ 为模块详情。类型段固定为保留字，包名挂在类型段
// 之下，包名与类型词永不冲突（如 PyPI 包 npm 的详情是 /browse/pypi/npm/）。
// 裸 /browse/ 无总列表页，404 由导航选择类型。
func (s *Server) handleBrowse(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/browse/"), "/")
	if rest == "" {
		http.NotFound(w, r)
		return
	}
	if rest == "python" {
		s.handlePythonBrowse(w, r)
		return
	}
	if rest == "node" {
		s.handleNodeBrowse(w, r)
		return
	}
	if rest == "golang" {
		s.handleGolangBrowse(w, r)
		return
	}
	if rest == "jdk" {
		s.handleJDKBrowse(w, r)
		return
	}
	if rest == "maven" {
		s.handleMavenBrowse(w, r)
		return
	}
	if coord, ok := strings.CutPrefix(rest, "maven/"); ok && coord != "" {
		s.handleMavenPkgPage(w, r, coord)
		return
	}
	if rest == "npm" {
		s.handleNpmBrowse(w, r)
		return
	}
	if name, ok := strings.CutPrefix(rest, "npm/"); ok && name != "" {
		s.handleNpmPkgPage(w, r, name)
		return
	}
	if rest == "gomod" {
		s.handleGomodBrowse(w, r)
		return
	}
	// gomod 详情：模块路径本身含多段斜杠，取 gomod/ 后的全部（含斜杠）
	if name, ok := strings.CutPrefix(rest, "gomod/"); ok && name != "" {
		s.handleGomodPkgPage(w, r, name)
		return
	}
	if rest == "pypi" {
		type row struct {
			Name  string
			Count int
			Size  int64
		}
		var rows []row
		names, err := s.listPackages()
		if err == nil {
			for _, name := range names {
				files, err := s.listDistFiles(name)
				if err != nil {
					continue
				}
				var total int64
				for _, f := range files {
					total += f.Size
				}
				rows = append(rows, row{Name: name, Count: len(files), Size: total})
			}
		}
		s.render(w, r, browseTpl, map[string]any{"Rows": rows, "Host": r.Host, "Msg": r.URL.Query().Get("msg")})
		return
	}
	if name, ok := strings.CutPrefix(rest, "pypi/"); ok && name != "" {
		name := pypi.NormalizeName(name)
		files, err := s.listDistFiles(name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		s.render(w, r, browsePkgTpl, map[string]any{"Name": name, "Files": files})
		return
	}
	http.NotFound(w, r)
}

// handleUploadPage 渲染上传表单页；POST 也接收（表单直接提交到本页路径，便于带结果提示）。
func (s *Server) handleUploadPage(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		s.handleUploadAPI(w, r)
		return
	}
	s.render(w, r, uploadTpl, map[string]any{"Msg": r.URL.Query().Get("msg")})
}

// uploadResult 是 /api/upload 的 JSON 响应。
type uploadResult struct {
	Status string `json:"status"` // ok（新增）或 skipped（已存在同哈希）
	Path   string `json:"path"`   // 落盘相对路径
}

// handleUploadAPI 处理上传（客户端与网页共用）。
//
// multipart 表单字段：type（pypi|python|npm|node|golang|gomod）、name（pypi/npm 包名或 gomod 模块路径）、
// tag（python 构建标签或 node 版本号）、sha256（期望哈希，可选）、file（文件
// 本体）。落盘前校验期望哈希；目标已存在且哈希一致时幂等跳过，不一致时返回
// 409 拒绝覆盖。写入采用 .part 临时文件 + rename 原子落盘。
func (s *Server) handleUploadAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "仅支持 POST", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 512<<20)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		http.Error(w, "解析上传表单失败: "+err.Error(), http.StatusBadRequest)
		return
	}
	typ := r.FormValue("type")
	name := r.FormValue("name")
	tag := r.FormValue("tag")
	wantHash := strings.ToLower(strings.TrimSpace(r.FormValue("sha256")))
	file, hdr, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "缺少文件字段 file", http.StatusBadRequest)
		return
	}
	defer file.Close()
	// 纵深防御：Go 的 multipart 已将文件名剥为基名，此处再拦一次带分隔符的形式
	if strings.ContainsAny(hdr.Filename, "/\\") {
		http.Error(w, "文件名不能包含路径分隔符", http.StatusBadRequest)
		return
	}
	filename := filepath.Base(hdr.Filename)
	if !fileRe.MatchString(filename) {
		http.Error(w, "文件名包含非法字符", http.StatusBadRequest)
		return
	}

	var dest string // 相对 root 的落盘路径
	var overwrite bool
	switch typ {
	case "pypi":
		if name == "" {
			// 网页上传内部包：从文件名首段 "-" 前取包名再规范化
			head, _, _ := strings.Cut(filename, "-")
			if head == "" {
				http.Error(w, "无法从文件名解析包名，请填写包名", http.StatusBadRequest)
				return
			}
			name = head
		}
		name = pypi.NormalizeName(name)
		if !nameRe.MatchString(name) {
			http.Error(w, "包名包含非法字符", http.StatusBadRequest)
			return
		}
		dest = filepath.Join("pypi", name, filename)
	case "python":
		if !tagRe.MatchString(tag) {
			http.Error(w, "python 上传的 tag 必须是 8 位日期数字", http.StatusBadRequest)
			return
		}
		dest = filepath.Join("python", tag, filename)
	case "npm":
		if name == "" {
			// scoped 包的 tarball 文件名不含 scope 前缀，无法从文件名反推包名
			http.Error(w, "npm 上传必须提供包名（scoped 包含 @scope/ 前缀）", http.StatusBadRequest)
			return
		}
		if !npm.ValidName(name) {
			http.Error(w, "npm 包名包含非法字符", http.StatusBadRequest)
			return
		}
		dest = filepath.Join("npm", filepath.FromSlash(name), filename)
	case "node":
		if !nodeVerRe.MatchString(tag) {
			http.Error(w, "node 上传的 tag 必须是 v 开头的三段版本（如 v22.14.0）", http.StatusBadRequest)
			return
		}
		dest = filepath.Join("node", tag, filename)
	case "golang":
		// flat 布局：归档文件名即含版本（go1.23.4.linux-amd64.tar.gz），
		// 不使用 name/tag；fileRe 白名单已挡住路径分隔符
		dest = filepath.Join("golang", filename)
	case "gomod":
		if name == "" {
			// 版本文件名（v1.2.3.mod）不含模块路径，无法从文件名反推
			http.Error(w, "gomod 上传必须提供模块路径（name 字段）", http.StatusBadRequest)
			return
		}
		if !gomod.ValidModulePath(name) {
			http.Error(w, "gomod 模块路径包含非法字符", http.StatusBadRequest)
			return
		}
		if !gomod.FileRe.MatchString(filename) {
			http.Error(w, "gomod 文件名必须是 版本.mod/.zip/.info 形式（如 v1.9.1.zip）", http.StatusBadRequest)
			return
		}
		dest = filepath.Join("gomod", filepath.FromSlash(name), "@v", filename)
	case "jdk":
		// flat 布局：支持任意来源 JDK 归档，不使用 name/tag
		dest = filepath.Join("jdk", filename)
	case "maven":
		groupID, artifactID, ok := maven.ValidCoord(name)
		if !ok {
			http.Error(w, "maven 上传的 name 必须是 groupId:artifactId 形式（如 org.apache.commons:commons-lang3）", http.StatusBadRequest)
			return
		}
		if !maven.ValidVersion(tag) {
			http.Error(w, "maven 上传的 tag 必须是合法版本号（如 3.14.0 或 1.0.0-SNAPSHOT）", http.StatusBadRequest)
			return
		}
		if _, _, isChecksum := maven.SplitChecksumSuffix(filename); isChecksum {
			http.Error(w, "无需上传校验和文件（.sha1/.md5/.sha256/.sha512），服务端会自动计算", http.StatusBadRequest)
			return
		}
		dest = filepath.Join("maven", filepath.FromSlash(maven.GroupToPath(groupID)), artifactID, tag, filename)
		overwrite = maven.IsSnapshot(tag)
	default:
		http.Error(w, "type 必须是 pypi、python、npm、node、golang、gomod、jdk 或 maven", http.StatusBadRequest)
		return
	}

	result, status, err := s.storeUploadWithOverwrite(dest, wantHash, clientIP(r), overwrite, file)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	if strings.Contains(r.Header.Get("Content-Type"), "multipart/form-data") && r.Referer() != "" {
		// 网页表单提交：带结果提示重定向回上传页
		msg := fmt.Sprintf("上传成功: %s (%s)", result.Path, result.Status)
		http.Redirect(w, r, s.cfg.BasePath+"/upload?msg="+msg, http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

// storeUpload 将上传内容原子写入 dest，处理哈希校验与幂等跳过。
//
//	@param dest string 相对 root 的目标路径（已通过白名单校验）。
//	@param wantHex string 调用方提供的期望 sha256，空串表示不校验。
//	@param ip string 上传来源 IP（clientIP 的结果），仅用于成功日志。
//	@param src io.Reader 文件内容。
//	@return uploadResult 落盘结果。
//	@return int 错误时的 HTTP 状态码，成功时忽略。
//	@return error 处理失败的原因；目标已存在但哈希不一致时状态码为 409。
func (s *Server) storeUpload(dest, wantHex, ip string, src io.Reader) (uploadResult, int, error) {
	return s.storeUploadWithOverwrite(dest, wantHex, ip, false, src)
}

// storeUploadWithOverwrite 将上传内容原子写入 dest；overwrite 为 true 时
// （仅用于 maven -SNAPSHOT 目录）允许同名异内容覆盖并清理旧校验和缓存。
func (s *Server) storeUploadWithOverwrite(dest, wantHex, ip string, overwrite bool, src io.Reader) (uploadResult, int, error) {
	abs := filepath.Join(s.cfg.Root, dest)
	dir := filepath.Dir(abs)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return uploadResult{}, http.StatusInternalServerError, fmt.Errorf("创建目录失败: %w", err)
	}
	// 先写临时文件并计算实际哈希，再决定跳过/冲突/落盘
	tmp, err := os.CreateTemp(dir, ".part-*")
	if err != nil {
		return uploadResult{}, http.StatusInternalServerError, fmt.Errorf("创建临时文件失败: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // rename 成功后 Remove 报错可忽略
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), src); err != nil {
		tmp.Close()
		return uploadResult{}, http.StatusInternalServerError, fmt.Errorf("写入临时文件失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return uploadResult{}, http.StatusInternalServerError, err
	}
	gotHex := hex.EncodeToString(h.Sum(nil))
	if wantHex != "" && wantHex != gotHex {
		return uploadResult{}, http.StatusBadRequest, fmt.Errorf("哈希校验失败: 期望 %s 实际 %s", wantHex, gotHex)
	}
	if existing, err := s.fileSHA256(abs); err == nil {
		if existing == gotHex {
			return uploadResult{Status: "skipped", Path: dest}, 0, nil
		}
		if !overwrite {
			return uploadResult{}, http.StatusConflict, fmt.Errorf("目标已存在且内容不同，如需覆盖请先人工删除: %s", abs)
		}
		clearChecksumCaches(abs)
	}
	if err := os.Rename(tmpName, abs); err != nil {
		return uploadResult{}, http.StatusInternalServerError, fmt.Errorf("落盘失败: %w", err)
	}
	_ = os.WriteFile(abs+".sha256", []byte(gotHex+"\n"), 0o644)
	log.Printf("已接收 ip=%s %s (sha256=%s)", ip, dest, gotHex[:12])
	return uploadResult{Status: "ok", Path: dest}, 0, nil
}
