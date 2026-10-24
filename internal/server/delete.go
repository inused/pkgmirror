// 删除能力：/api/delete 接口（客户端 JSON 与网页表单共用）、三类依赖
// 图按需构建（pypi METADATA / npm packument / gomod .mod）、级联 victim
// 计算（反向可达 mark-sweep）与物理删除执行。设计见 docs/删除设计.md。
package server

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"pkgmirror/internal/golang"
	"pkgmirror/internal/gomod"
	"pkgmirror/internal/npm"
	"pkgmirror/internal/pypi"
)

// deleteRequest 是 /api/delete 的 JSON 请求体（CLI 端；网页表单仅用
// Type 与 Name 两个字段，无 dry-run 与级联）。
type deleteRequest struct {
	Type   string `json:"type"`   // 镜像类型：pypi/python/npm/node/golang/gomod
	Name   string `json:"name"`   // 包名 / 模块路径 / 版本（按类型）
	Deps   bool   `json:"deps"`   // 级联删除依赖项（仅 pypi/npm/gomod）
	DryRun bool   `json:"dryRun"` // true 只返回清单不执行
}

// deleteFile 是删除清单中的一个文件。
type deleteFile struct {
	Path string `json:"path"` // 相对 root 的路径，/ 分隔
	Size int64  `json:"size"` // 字节数
}

// deleteUnit 是一个删除单元（整包 / 整模块 / 版本组）的展示清单。
type deleteUnit struct {
	Name  string       `json:"name"`  // 包名 / 模块路径 / 版本参数
	Files []deleteFile `json:"files"` // 将删文件（含 .sha256 伴随文件）
	Size  int64        `json:"size"`  // 文件总大小
}

// deleteResult 是 /api/delete 的 JSON 响应。
type deleteResult struct {
	Status   string       `json:"status"`             // preview（dryRun）或 ok（已删除）
	Targets  []deleteUnit `json:"targets"`            // 删除目标
	Cascades []deleteUnit `json:"cascades,omitempty"` // 级联删除的依赖包（deps 时）
	Count    int          `json:"count"`              // 文件总数（目标 + 级联）
	Total    int64        `json:"total"`              // 字节总数（目标 + 级联）
}

// deleteAction 是一个单元的展示清单与执行动作。
type deleteAction struct {
	unit   deleteUnit
	remove func() error
}

// handleDeleteAPI 处理删除（客户端 JSON 与网页表单共用）。
//
// JSON 请求 {type,name,deps,dryRun}，dryRun=true 只返回清单；网页表单
// （urlencoded，字段 type/name）删除成功后 303 重定向回 Referer 并带
// 结果提示。删除前网页端以 confirm() 确认，客户端先 dry-run 预览。
// 仅接受 POST：删除是破坏性操作，GET 不得触发（防爬虫 / 预取误删）。
func (s *Server) handleDeleteAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "仅支持 POST", http.StatusMethodNotAllowed)
		return
	}
	var req deleteRequest
	form := false
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		form = true
		if err := r.ParseForm(); err != nil {
			http.Error(w, "解析表单失败: "+err.Error(), http.StatusBadRequest)
			return
		}
		req = deleteRequest{Type: r.PostFormValue("type"), Name: r.PostFormValue("name")}
	} else {
		body, err := io.ReadAll(io.LimitReader(r.Body, 4<<10))
		if err != nil {
			http.Error(w, "读取请求失败: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "请求体须是 JSON {type,name,deps,dryRun}: "+err.Error(), http.StatusBadRequest)
			return
		}
	}
	result, status, err := s.planAndDelete(req)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	if !req.DryRun {
		cascadeDesc := "无"
		if len(result.Cascades) > 0 {
			names := make([]string, len(result.Cascades))
			for i, c := range result.Cascades {
				names[i] = c.Name
			}
			cascadeDesc = strings.Join(names, ",")
		}
		log.Printf("已删除 ip=%s %s %s 文件=%d 释放=%s 级联=%s", clientIP(r), req.Type, req.Name, result.Count, humanSize(result.Total), cascadeDesc)
	}
	if form {
		back := r.Referer()
		if back == "" {
			back = "/"
		}
		sep := "?"
		if strings.Contains(back, "?") {
			sep = "&"
		}
		msg := url.QueryEscape(fmt.Sprintf("已删除 %s（%s）：%d 个文件，释放 %s", req.Type, req.Name, result.Count, humanSize(result.Total)))
		http.Redirect(w, r, back+sep+"msg="+msg, http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

// planAndDelete 校验删除请求、构建清单（含级联依赖）并执行（或仅预览）。
//
//	@param req deleteRequest 删除请求。
//	@return deleteResult 预览或执行结果清单。
//	@return int 错误时的 HTTP 状态码，成功时忽略。
//	@return error 参数非法、目标不存在或部分文件删除失败的原因。
func (s *Server) planAndDelete(req deleteRequest) (deleteResult, int, error) {
	switch req.Type {
	case "pypi", "npm", "gomod":
		// 依赖类型，支持 --deps 级联
	case "python", "node", "golang":
		if req.Deps {
			return deleteResult{}, http.StatusBadRequest, fmt.Errorf("%s 安装包无依赖概念，不支持 --deps", req.Type)
		}
	default:
		return deleteResult{}, http.StatusBadRequest, fmt.Errorf("type 必须是 pypi、python、npm、node、golang 或 gomod")
	}
	targets, status, err := s.collectTargets(req.Type, req.Name)
	if err != nil {
		return deleteResult{}, status, err
	}
	var cascades []deleteAction
	if req.Deps {
		if cascades, err = s.collectCascades(req.Type, req.Name); err != nil {
			return deleteResult{}, http.StatusInternalServerError, err
		}
	}
	res := deleteResult{Status: "preview", Targets: []deleteUnit{}, Cascades: []deleteUnit{}}
	if !req.DryRun {
		res.Status = "ok"
	}
	for _, a := range targets {
		res.Targets = append(res.Targets, a.unit)
		res.Count += len(a.unit.Files)
		res.Total += a.unit.Size
	}
	for _, a := range cascades {
		res.Cascades = append(res.Cascades, a.unit)
		res.Count += len(a.unit.Files)
		res.Total += a.unit.Size
	}
	if req.DryRun {
		return res, 0, nil
	}
	var failures []string
	for _, a := range append(targets, cascades...) {
		if err := a.remove(); err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", a.unit.Name, err))
		}
	}
	if len(failures) > 0 {
		return res, http.StatusInternalServerError, fmt.Errorf("以下 %d 项删除失败：\n%s", len(failures), strings.Join(failures, "\n"))
	}
	return res, 0, nil
}

// collectTargets 按类型收集删除目标单元；目标不存在返回 404。
//
//	@param typ string 镜像类型。
//	@param name string 删除目标（包名 / 模块路径 / 版本参数）。
//	@return []deleteAction 目标单元清单（安装包类型可为多个版本目录/文件组）。
//	@return int 错误时的 HTTP 状态码。
//	@return error 参数非法或目标不存在的原因。
func (s *Server) collectTargets(typ, name string) ([]deleteAction, int, error) {
	switch typ {
	case "pypi":
		name = pypi.NormalizeName(name)
		if !nameRe.MatchString(name) {
			return nil, http.StatusBadRequest, fmt.Errorf("pypi 包名包含非法字符")
		}
		return s.dirActions(typ, name, filepath.Join("pypi", name), nil)
	case "npm":
		if !npm.ValidName(name) {
			return nil, http.StatusBadRequest, fmt.Errorf("npm 包名包含非法字符")
		}
		return s.dirActions(typ, name, filepath.Join("npm", filepath.FromSlash(name)), s.npmScopeCleanup(name))
	case "gomod":
		if !gomod.ValidModulePath(name) {
			return nil, http.StatusBadRequest, fmt.Errorf("gomod 模块路径包含非法字符")
		}
		return s.dirActions(typ, name, filepath.Join("gomod", filepath.FromSlash(name)), s.gomodParentCleanup(name))
	case "python":
		return s.pythonActions(name)
	case "node":
		return s.nodeActions(name)
	case "golang":
		return s.golangActions(name)
	default:
		return nil, http.StatusBadRequest, fmt.Errorf("未知类型 %q", typ)
	}
}

// dirActions 构建目录型删除单元：目录下全部文件（含 .sha256 与 .part
// 临时文件）计入清单，执行动作为整目录 RemoveAll。
//
//	@param typ string 镜像类型（错误信息用）。
//	@param name string 展示名（错误信息用）。
//	@param relDir string 相对 root 的目标目录（已过白名单校验）。
//	@param cleanup func() 删除成功后追加执行的清理动作（空父目录），可为 nil。
//	@return []deleteAction 单元素目标单元。
//	@return int 错误时的 HTTP 状态码。
//	@return error 目录不存在时的错误。
func (s *Server) dirActions(typ, name, relDir string, cleanup func()) ([]deleteAction, int, error) {
	abs := filepath.Join(s.cfg.Root, relDir)
	if info, err := os.Stat(abs); err != nil || !info.IsDir() {
		return nil, http.StatusNotFound, fmt.Errorf("%s %s 不存在", typ, name)
	}
	unit := deleteUnit{Name: name}
	// 统计失败的文件不计入清单（RemoveAll 仍会删除它），清单口径是
	// "预期删除的内容"，与实际释放字节数可能极小偏差
	_ = filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, e := d.Info(); e == nil {
			if rel, e := filepath.Rel(s.cfg.Root, p); e == nil {
				unit.Files = append(unit.Files, deleteFile{Path: filepath.ToSlash(rel), Size: info.Size()})
				unit.Size += info.Size()
			}
		}
		return nil
	})
	return []deleteAction{{unit: unit, remove: func() error {
		if err := os.RemoveAll(abs); err != nil {
			return err
		}
		if cleanup != nil {
			cleanup()
		}
		return nil
	}}}, 0, nil
}

// fileActions 构建文件型删除单元：files 为绝对路径列表（应含伴随
// .sha256），执行时逐文件删除，全删后清理 dirs 中变空的目录。
//
//	@param typ string 镜像类型（错误信息用）。
//	@param name string 展示名（错误信息与清单用）。
//	@param files []string 待删文件的绝对路径。
//	@param dirs []string 删后需清理的空目录（绝对路径，重复自动去重）。
//	@return []deleteAction 单元素目标单元。
//	@return int 错误时的 HTTP 状态码。
//	@return error files 为空时的错误。
func (s *Server) fileActions(typ, name string, files, dirs []string) ([]deleteAction, int, error) {
	if len(files) == 0 {
		return nil, http.StatusNotFound, fmt.Errorf("%s %s 不存在", typ, name)
	}
	unit := deleteUnit{Name: name}
	for _, f := range files {
		info, err := os.Stat(f)
		if err != nil {
			continue
		}
		if rel, e := filepath.Rel(s.cfg.Root, f); e == nil {
			unit.Files = append(unit.Files, deleteFile{Path: filepath.ToSlash(rel), Size: info.Size()})
			unit.Size += info.Size()
		}
	}
	seen := map[string]bool{}
	return []deleteAction{{unit: unit, remove: func() error {
		for _, f := range files {
			if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		for _, d := range dirs {
			if seen[d] {
				continue
			}
			seen[d] = true
			_ = os.Remove(d) // 非空即失败，忽略
		}
		return nil
	}}}, 0, nil
}

// pyVerRe 是 python 删除目标的版本参数（3.12.15 精确、3.12 前缀；t 为
// free-threaded 构建变体）。
var pyVerRe = regexp.MustCompile(`^\d+\.\d+(\.\d+)?t?$`)

// nodeVerArgRe 是 node 删除目标的版本目录参数（v22.14.0 精确、v22 前缀）。
var nodeVerArgRe = regexp.MustCompile(`^v\d+\.\d+(\.\d+)?$`)

// goVerArgRe 是 golang 删除目标的版本参数（1.23.4 精确、1.23 前缀）。
var goVerArgRe = regexp.MustCompile(`^\d+\.\d+(\.\d+)?$`)

// versionArgMatch 判断完整版本 ver 是否命中删除参数 arg：精确相等，或
// arg 为两段形式（3.12 / v22 / 1.23）时前缀匹配该系列全部补丁版。
//
//	@param arg string 删除请求中的版本参数。
//	@param ver string 文件名 / 目录名解析出的完整版本。
//	@return bool 命中时为 true。
func versionArgMatch(arg, ver string) bool {
	if arg == ver {
		return true
	}
	return strings.Count(arg, ".") == 1 && strings.HasPrefix(ver, arg+".")
}

// pythonActions 收集指定 Python 版本的全部安装包文件（跨构建 tag，
// 含自然命中的 .sha256 伴随文件），删后清理变空的 tag 目录。
//
//	@param arg string 版本参数（3.12.15 或 3.12）。
//	@return []deleteAction 目标单元。
//	@return int 错误时的 HTTP 状态码。
//	@return error 参数非法或无匹配文件时的错误。
func (s *Server) pythonActions(arg string) ([]deleteAction, int, error) {
	if !pyVerRe.MatchString(arg) {
		return nil, http.StatusBadRequest, fmt.Errorf("python 版本参数须形如 3.12 或 3.12.15")
	}
	var files []string
	var dirs []string
	tags, _ := s.listPythonTags()
	for _, tag := range tags {
		dir := filepath.Join(s.cfg.Root, "python", tag)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			// .sha256 伴随文件解析出相同版本会自然命中，无需单独补录
			if e.IsDir() || strings.HasPrefix(e.Name(), ".part-") || !versionArgMatch(arg, pythonVersionOf(e.Name())) {
				continue
			}
			files = append(files, filepath.Join(dir, e.Name()))
			dirs = append(dirs, dir)
		}
	}
	return s.fileActions("python", arg, files, dirs)
}

// nodeActions 收集匹配版本参数的全部版本目录（每个目录一个单元）。
//
//	@param arg string 版本参数（v22.14.0 或 v22）。
//	@return []deleteAction 版本目录单元列表（v22 可命中多个）。
//	@return int 错误时的 HTTP 状态码。
//	@return error 参数非法或无匹配目录时的错误。
func (s *Server) nodeActions(arg string) ([]deleteAction, int, error) {
	if !nodeVerArgRe.MatchString(arg) {
		return nil, http.StatusBadRequest, fmt.Errorf("node 版本参数须形如 v22 或 v22.14.0")
	}
	vers, _ := s.listNodeVersions()
	var acts []deleteAction
	for _, ver := range vers {
		if !versionArgMatch(arg, ver) {
			continue
		}
		act, _, err := s.dirActions("node", ver, filepath.Join("node", ver), nil)
		if err != nil {
			continue
		}
		acts = append(acts, act...)
	}
	if len(acts) == 0 {
		return nil, http.StatusNotFound, fmt.Errorf("node %s 不存在", arg)
	}
	return acts, 0, nil
}

// golangActions 收集匹配版本参数的全部归档文件（含自然命中的 .sha256）。
//
//	@param arg string 版本参数（1.23.4 或 1.23）。
//	@return []deleteAction 目标单元。
//	@return int 错误时的 HTTP 状态码。
//	@return error 参数非法或无匹配文件时的错误。
func (s *Server) golangActions(arg string) ([]deleteAction, int, error) {
	// 兼容带 go 前缀的写法（页面按钮传 VersionOf 的 "go1.23.4" 形式）
	arg = strings.TrimPrefix(arg, "go")
	if !goVerArgRe.MatchString(arg) {
		return nil, http.StatusBadRequest, fmt.Errorf("golang 版本参数须形如 1.23 或 1.23.4")
	}
	entries, err := os.ReadDir(filepath.Join(s.cfg.Root, "golang"))
	if err != nil {
		return nil, http.StatusNotFound, fmt.Errorf("golang %s 不存在", arg)
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".part-") || !versionArgMatch("go"+arg, golang.VersionOf(e.Name())) {
			continue
		}
		files = append(files, filepath.Join(s.cfg.Root, "golang", e.Name()))
	}
	return s.fileActions("golang", arg, files, nil)
}

// npmScopeCleanup 返回删除 scoped 包后清理可能变空的 @scope 目录的
// 动作；普通包返回 nil（无父目录需要清理）。
//
//	@param name string 完整 npm 包名。
//	@return func() 清理动作。
func (s *Server) npmScopeCleanup(name string) func() {
	if !strings.HasPrefix(name, "@") {
		return nil
	}
	scopeDir := filepath.Join(s.cfg.Root, "npm", strings.SplitN(name, "/", 2)[0])
	return func() { _ = os.Remove(scopeDir) }
}

// gomodParentCleanup 返回删除模块目录后逐级向上清理空的模块路径父
// 目录的动作（os.Remove 只删空目录，非空失败即停止上溯）。
//
//	@param mod string 原始模块路径。
//	@return func() 清理动作。
func (s *Server) gomodParentCleanup(mod string) func() {
	base := filepath.Join(s.cfg.Root, "gomod")
	return func() {
		dir := filepath.Dir(filepath.Join(base, filepath.FromSlash(mod)))
		for dir != base && strings.HasPrefix(dir, base+string(filepath.Separator)) {
			if os.Remove(dir) != nil {
				return
			}
			dir = filepath.Dir(dir)
		}
	}
}

// collectCascades 计算并收集级联删除单元：目标删除后不再被任何幸存包
// 引用的传递依赖（victims 一定存在于镜像中，collectTargets 不会 404）。
//
//	@param typ string 依赖类型（pypi/npm/gomod）。
//	@param target string 删除目标的规范名。
//	@return []deleteAction 级联单元列表。
//	@return error 建图或单元收集失败的原因。
func (s *Server) collectCascades(typ, target string) ([]deleteAction, error) {
	var graph map[string][]string
	var all []string
	switch typ {
	case "pypi":
		graph, all = s.pypiDepGraph()
	case "npm":
		graph, all = s.npmDepGraph()
	case "gomod":
		graph, all = s.gomodDepGraph()
	default:
		return nil, nil
	}
	var acts []deleteAction
	for _, v := range cascadeVictims(graph, all, target) {
		act, _, err := s.collectTargets(typ, v)
		if err != nil {
			return nil, fmt.Errorf("收集级联目标 %s 失败: %w", v, err)
		}
		acts = append(acts, act...)
	}
	return acts, nil
}

// cascadeVictims 计算删除 target 后可一并删除的传递依赖：
//
//	victims = closure(target) − reachable(roots)
//	closure(target) = target 沿依赖边的传递闭包（依赖的依赖）
//	roots = 全部包 − {target} − closure(target)（幸存根）
//	reachable(roots) = roots 自身及其传递可达
//
// 成环依赖与被幸存包引用的公共依赖天然保留；图不含指向镜像外包的边。
//
//	@param graph map[string][]string 依赖边（包 → 依赖包列表）。
//	@param all []string 全部包名（图的节点集）。
//	@param target string 删除目标。
//	@return []string 排序后的级联删除包名列表。
func cascadeVictims(graph map[string][]string, all []string, target string) []string {
	closure := reachSet(graph, []string{target}, target)
	roots := make([]string, 0, len(all))
	for _, p := range all {
		if p != target && !closure[p] {
			roots = append(roots, p)
		}
	}
	keep := reachSet(graph, roots, "")
	var victims []string
	for p := range closure {
		if !keep[p] {
			victims = append(victims, p)
		}
	}
	sort.Strings(victims)
	return victims
}

// reachSet 返回 seeds 自身（不含 exclude）沿依赖边的传递可达集合。
//
//	@param graph map[string][]string 依赖边。
//	@param seeds []string 起点（target 场景下 target 自身不计入可达集，
//	 仅作为遍历起点）。
//	@param exclude string 不计入结果但仍沿其边遍历的节点（target 场景
//	 传 target：target 成环自依赖时不把自己算进闭包）。
//	@return map[string]bool 可达集合。
func reachSet(graph map[string][]string, seeds []string, exclude string) map[string]bool {
	seen := map[string]bool{}
	var stack []string
	for _, p := range seeds {
		stack = append(stack, p)
	}
	for len(stack) > 0 {
		p := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, d := range graph[p] {
			if seen[d] {
				continue
			}
			seen[d] = true
			stack = append(stack, d)
		}
	}
	if exclude != "" {
		delete(seen, exclude)
	}
	return seen
}

// pypiDepGraph 构建当前镜像的 PyPI 依赖图：每个包的全部发行文件解析
// Requires-Dist 的并集作为该包的依赖边（文件元数据缺失按无边处理，
// 级联偏保守）；边只保留指向镜像内已存在包的部分。
//
//	@return map[string][]string 依赖边（规范包名 → 依赖包名列表）。
//	@return []string 全部包名。
func (s *Server) pypiDepGraph() (map[string][]string, []string) {
	pkgs, _ := s.listPackages()
	graph := make(map[string][]string, len(pkgs))
	for _, name := range pkgs {
		graph[name] = nil
	}
	for _, name := range pkgs {
		files, err := s.listDistFiles(name)
		if err != nil {
			continue
		}
		deps := map[string]bool{}
		for _, f := range files {
			names, err := pypi.DepNamesFromArchive(filepath.Join(s.cfg.Root, "pypi", name, f.Name))
			if err != nil {
				continue
			}
			for _, d := range names {
				deps[d] = true
			}
		}
		for d := range deps {
			if _, ok := graph[d]; ok {
				graph[name] = append(graph[name], d)
			}
		}
		sort.Strings(graph[name])
	}
	return graph, pkgs
}

// npmDepGraph 构建当前镜像的 npm 依赖图：每包读 packument.json，取已
// 镜像 tarball 对应版本的依赖并集作为边。
//
//	@return map[string][]string 依赖边（完整包名 → 依赖包名列表）。
//	@return []string 全部包名。
func (s *Server) npmDepGraph() (map[string][]string, []string) {
	rows, _ := s.listNpmPackages()
	graph := make(map[string][]string, len(rows))
	for _, row := range rows {
		graph[row.Name] = nil
	}
	for _, row := range rows {
		dir := filepath.Join(s.cfg.Root, "npm", filepath.FromSlash(row.Name))
		tarballs := map[string]bool{}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".tgz") {
				tarballs[e.Name()] = true
			}
		}
		body, err := os.ReadFile(filepath.Join(dir, "packument.json"))
		if err != nil {
			continue
		}
		names, err := npm.DepNamesForTarballs(body, func(f string) bool { return tarballs[f] })
		if err != nil {
			continue
		}
		for _, d := range names {
			if _, ok := graph[d]; ok {
				graph[row.Name] = append(graph[row.Name], d)
			}
		}
	}
	return graph, namesOf(rows)
}

// namesOf 提取 npm 包行数据的包名列表。
func namesOf(rows []npmPkgRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Name
	}
	return out
}

// gomodDepGraph 构建当前镜像的 Go 模块依赖图：每模块读 @v 下全部 .mod
// 的 require 声明并集作为边（复用下载端同款解析）。
//
//	@return map[string][]string 依赖边（模块路径 → 依赖模块路径列表）。
//	@return []string 全部模块路径。
func (s *Server) gomodDepGraph() (map[string][]string, []string) {
	rows, _ := s.listGoModules()
	graph := make(map[string][]string, len(rows))
	for _, row := range rows {
		graph[row.Name] = nil
	}
	for _, row := range rows {
		vdir := filepath.Join(s.cfg.Root, "gomod", filepath.FromSlash(row.Name), "@v")
		entries, err := os.ReadDir(vdir)
		if err != nil {
			continue
		}
		seen := map[string]bool{}
		var deps []string
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".mod") {
				continue
			}
			body, err := os.ReadFile(filepath.Join(vdir, e.Name()))
			if err != nil {
				continue
			}
			for _, mv := range gomod.ParseRequires(string(body)) {
				if _, ok := graph[mv.Module]; ok && !seen[mv.Module] {
					seen[mv.Module] = true
					deps = append(deps, mv.Module)
				}
			}
		}
		sort.Strings(deps)
		graph[row.Name] = deps
	}
	all := make([]string, len(rows))
	for i, r := range rows {
		all[i] = r.Name
	}
	return graph, all
}
