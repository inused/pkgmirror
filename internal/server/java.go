// Java 生态服务端实现：JDK 安装包分发（/mirror/jdk/、/browse/jdk/）与
// Maven 2 仓库协议（/mirror/maven/ 支持 GET/HEAD/PUT、动态 maven-metadata.xml、
// -SNAPSHOT 覆盖、按需计算缓存 .sha1/.md5/.sha256/.sha512，以及 /browse/maven/）。
// 设计见 docs/java设计.md。
package server

import (
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"pkgmirror/internal/jdk"
	"pkgmirror/internal/maven"
)

// --- JDK 安装包分发与浏览 ---

// handleJDK 提供 JDK 安装包下载：/mirror/jdk/{file} 为 flat 布局归档下载
// （含伴随 .sha256 缓存），裸根 404（人用列表页在 /browse/jdk/）。
func (s *Server) handleJDK(w http.ResponseWriter, r *http.Request) {
	filename := strings.Trim(strings.TrimPrefix(r.URL.Path, "/mirror/jdk/"), "/")
	if filename == "" {
		http.NotFound(w, r)
		return
	}
	if !fileRe.MatchString(filename) {
		logAccess(r, "缺失", http.StatusNotFound, 0)
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(s.cfg.Root, "jdk", filename)
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		logAccess(r, "缺失", http.StatusNotFound, 0)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		s.renderBody(w, r, jdk404Tpl, map[string]any{"Path": r.URL.Path})
		return
	}
	logAccess(r, "下载", http.StatusOK, info.Size())
	http.ServeFile(w, r, path)
}

// jdkRow 是 JDK 安装包浏览页的一行数据。
type jdkRow struct {
	Version  string
	Filename string
	Size     int64
}

// listJDKFiles 列出 jdk/ 下全部归档文件（跳过 .sha256 缓存与 .part 临时文件），
// 按识别出的版本号降序、文件名升序排列。
//
//	@return []jdkRow 归档列表。
//	@return error jdk/ 目录读取失败时的错误。
func (s *Server) listJDKFiles() ([]jdkRow, error) {
	entries, err := os.ReadDir(filepath.Join(s.cfg.Root, "jdk"))
	if err != nil {
		return nil, err
	}
	var rows []jdkRow
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), ".sha256") || strings.HasPrefix(e.Name(), ".part-") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		ver := jdk.VersionOf(e.Name())
		if ver == "" {
			ver = "-"
		}
		rows = append(rows, jdkRow{Version: ver, Filename: e.Name(), Size: info.Size()})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		vi, vj := rows[i].Version, rows[j].Version
		if vi == "-" {
			vi = ""
		}
		if vj == "-" {
			vj = ""
		}
		if c := jdk.CompareVersion(vi, vj); c != 0 {
			return c > 0
		}
		return rows[i].Filename < rows[j].Filename
	})
	return rows, nil
}

// handleJDKBrowse 渲染 JDK 安装包浏览页。
func (s *Server) handleJDKBrowse(w http.ResponseWriter, r *http.Request) {
	rows, _ := s.listJDKFiles()
	s.render(w, r, jdkTpl, map[string]any{"Rows": rows, "Host": r.Host, "Msg": r.URL.Query().Get("msg")})
}

// --- Maven 2 仓库协议（GET / HEAD / PUT）与浏览 ---

// mavenNotFound 返回 404 + HTML 提示页并记录缺失日志。
func (s *Server) mavenNotFound(w http.ResponseWriter, r *http.Request) {
	logAccess(r, "缺失", http.StatusNotFound, 0)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	if r.Method != http.MethodHead {
		s.renderBody(w, r, maven404Tpl, map[string]any{"Path": r.URL.Path})
	}
}

// handleMaven 提供标准 Maven 2 仓库协议（经全站 Basic auth 中间件）：
//   - GET / HEAD /mirror/maven/{gPath}/{a}/maven-metadata.xml[.<hash>]
//   - GET / HEAD /mirror/maven/{gPath}/{a}/{ver}/{file}[.<hash>]
//   - PUT        /mirror/maven/{gPath}/{a}/...（兼容 mvn deploy）
func (s *Server) handleMaven(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/mirror/maven/"), "/")
	if rest == "" {
		if r.Method == http.MethodPut {
			http.Error(w, "路径不能为空", http.StatusBadRequest)
			return
		}
		s.mavenNotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.handleMavenGet(w, r, rest)
	case http.MethodPut:
		s.handleMavenPut(w, r, rest)
	default:
		http.Error(w, "仅支持 GET、HEAD 与 PUT", http.StatusMethodNotAllowed)
	}
}

// handleMavenGet 处理 Maven 仓库的读取与探测请求。
func (s *Server) handleMavenGet(w http.ResponseWriter, r *http.Request, rest string) {
	segs := strings.Split(rest, "/")
	if len(segs) < 3 {
		s.mavenNotFound(w, r)
		return
	}
	last := segs[len(segs)-1]
	base, algo, isChecksum := maven.SplitChecksumSuffix(last)
	target := last
	if isChecksum {
		target = base
	}

	// 1. maven-metadata.xml（区分 -SNAPSHOT 版本级与 artifact 级）
	if target == "maven-metadata.xml" {
		if len(segs) >= 4 && maven.IsSnapshot(segs[len(segs)-2]) {
			s.serveMavenSnapshotMetadata(w, r, segs, isChecksum, algo)
			return
		}
		s.serveMavenArtifactMetadata(w, r, segs, isChecksum, algo)
		return
	}

	// 2. 普通构件文件（至少 4 段：{g1}/.../{artifactId}/{version}/{file}）
	if len(segs) < 4 {
		s.mavenNotFound(w, r)
		return
	}
	version := segs[len(segs)-2]
	artifactID := segs[len(segs)-3]
	groupID := strings.Join(segs[:len(segs)-3], ".")
	if !maven.ValidGroupID(groupID) || !maven.ValidArtifactID(artifactID) || !maven.ValidVersion(version) || !maven.ValidFilename(target) {
		s.mavenNotFound(w, r)
		return
	}
	mainPath := filepath.Join(s.cfg.Root, "maven", filepath.FromSlash(maven.GroupToPath(groupID)), artifactID, version, target)
	info, err := os.Stat(mainPath)
	if err != nil || info.IsDir() {
		s.mavenNotFound(w, r)
		return
	}
	if isChecksum {
		sum, err := s.fileHash(mainPath, algo)
		if err != nil {
			http.Error(w, "计算校验和失败: "+err.Error(), http.StatusInternalServerError)
			return
		}
		writeBytesResp(w, r, "text/plain; charset=utf-8", []byte(sum))
		return
	}
	if r.Method == http.MethodGet {
		logAccess(r, "下载", http.StatusOK, info.Size())
	}
	http.ServeFile(w, r, mainPath)
}

// serveMavenArtifactMetadata 动态扫描已镜像版本子目录合成 artifact 级 maven-metadata.xml。
func (s *Server) serveMavenArtifactMetadata(w http.ResponseWriter, r *http.Request, segs []string, isChecksum bool, algo string) {
	artifactID := segs[len(segs)-2]
	groupID := strings.Join(segs[:len(segs)-2], ".")
	if !maven.ValidGroupID(groupID) || !maven.ValidArtifactID(artifactID) {
		s.mavenNotFound(w, r)
		return
	}
	vers := s.listMavenArtifactVersions(groupID, artifactID)
	if len(vers) == 0 {
		s.mavenNotFound(w, r)
		return
	}
	data := maven.BuildArtifactMetadata(groupID, artifactID, vers, time.Now())
	if isChecksum {
		writeBytesResp(w, r, "text/plain; charset=utf-8", []byte(bytesHash(data, algo)))
		return
	}
	writeBytesResp(w, r, "application/xml; charset=utf-8", data)
}

// serveMavenSnapshotMetadata 返回 -SNAPSHOT 版本级 maven-metadata.xml：
// 磁盘已存（上传或 mvn deploy 写入）时优先原样返回；否则扫描目录内是否存在
// 时间戳构件动态合成；若只有非时间戳 *-SNAPSHOT.* 文件则返回 404 让 Maven 自动回退。
func (s *Server) serveMavenSnapshotMetadata(w http.ResponseWriter, r *http.Request, segs []string, isChecksum bool, algo string) {
	version := segs[len(segs)-2]
	artifactID := segs[len(segs)-3]
	groupID := strings.Join(segs[:len(segs)-3], ".")
	if !maven.ValidGroupID(groupID) || !maven.ValidArtifactID(artifactID) || !maven.ValidVersion(version) {
		s.mavenNotFound(w, r)
		return
	}
	dir := filepath.Join(s.cfg.Root, "maven", filepath.FromSlash(maven.GroupToPath(groupID)), artifactID, version)
	diskPath := filepath.Join(dir, "maven-metadata.xml")
	if info, err := os.Stat(diskPath); err == nil && !info.IsDir() {
		if isChecksum {
			sum, err := s.fileHash(diskPath, algo)
			if err != nil {
				http.Error(w, "计算校验和失败: "+err.Error(), http.StatusInternalServerError)
				return
			}
			writeBytesResp(w, r, "text/plain; charset=utf-8", []byte(sum))
			return
		}
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		http.ServeFile(w, r, diskPath)
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		s.mavenNotFound(w, r)
		return
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	data, ok := maven.BuildSnapshotMetadata(groupID, artifactID, version, names, time.Now())
	if !ok {
		s.mavenNotFound(w, r)
		return
	}
	if isChecksum {
		writeBytesResp(w, r, "text/plain; charset=utf-8", []byte(bytesHash(data, algo)))
		return
	}
	writeBytesResp(w, r, "application/xml; charset=utf-8", data)
}

// handleMavenPut 处理 mvn deploy 发起的 HTTP PUT 写入请求。
//
// 校验和文件与 artifact 级 maven-metadata.xml 的 PUT 直接消费请求体返回 200
// （服务端按主文件实时计算校验和、按目录实时合成 artifact 级 metadata）；
// 构件文件与 -SNAPSHOT 版本级 maven-metadata.xml 原子落盘返回 201
// （Release 同名异哈希返回 409，-SNAPSHOT 允许覆盖并清理旧哈希缓存）。
func (s *Server) handleMavenPut(w http.ResponseWriter, r *http.Request, rest string) {
	segs := strings.Split(rest, "/")
	if len(segs) < 3 {
		http.Error(w, "Maven 写入路径段数不足", http.StatusBadRequest)
		return
	}
	last := segs[len(segs)-1]
	base, _, isChecksum := maven.SplitChecksumSuffix(last)
	target := last
	if isChecksum {
		target = base
	}

	// 校验和文件或 artifact 级 maven-metadata.xml：验证路径基本合法后直接 200
	if isChecksum || (target == "maven-metadata.xml" && (len(segs) < 4 || !maven.IsSnapshot(segs[len(segs)-2]))) {
		if !maven.ValidFilename(target) {
			http.Error(w, "文件名非法", http.StatusBadRequest)
			return
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 4<<20))
		w.WriteHeader(http.StatusOK)
		return
	}

	if len(segs) < 4 {
		http.Error(w, "构件路径须为 {group}/{artifact}/{version}/{file}", http.StatusBadRequest)
		return
	}
	version := segs[len(segs)-2]
	artifactID := segs[len(segs)-3]
	groupID := strings.Join(segs[:len(segs)-3], ".")
	if !maven.ValidGroupID(groupID) || !maven.ValidArtifactID(artifactID) || !maven.ValidVersion(version) || !maven.ValidFilename(target) {
		http.Error(w, "Maven 坐标或文件名包含非法字符", http.StatusBadRequest)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 512<<20)
	dest := filepath.Join("maven", filepath.FromSlash(maven.GroupToPath(groupID)), artifactID, version, target)
	overwrite := maven.IsSnapshot(version)
	_, status, err := s.storeUploadWithOverwrite(dest, "", clientIP(r), overwrite, r.Body)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

// writeBytesResp 输出内存字节响应，自动设置 Content-Length 并在 HEAD 时仅写头。
func writeBytesResp(w http.ResponseWriter, r *http.Request, contentType string, data []byte) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.Write(data)
}

// fileHash 按指定算法（sha1 / md5 / sha256 / sha512）返回文件的十六进制小写哈希。
// 优先读同名 .{algo} 缓存，缺失时流式计算并 best-effort 写回缓存。
//
//	@param path string 主文件路径。
//	@param algo string 算法名（sha1 / md5 / sha256 / sha512）。
//	@return string 十六进制小写哈希。
//	@return error 文件读取失败或算法不支持时的错误。
func (s *Server) fileHash(path, algo string) (string, error) {
	cachePath := path + "." + algo
	if b, err := os.ReadFile(cachePath); err == nil {
		if sum := strings.TrimSpace(string(b)); sum != "" {
			return sum, nil
		}
	}
	h, err := newHasher(algo)
	if err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	_ = os.WriteFile(cachePath, []byte(sum+"\n"), 0o644)
	return sum, nil
}

// bytesHash 计算内存字节的指定算法十六进制小写哈希。
func bytesHash(data []byte, algo string) string {
	h, err := newHasher(algo)
	if err != nil {
		return ""
	}
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

func newHasher(algo string) (hash.Hash, error) {
	switch algo {
	case "sha1":
		return sha1.New(), nil
	case "md5":
		return md5.New(), nil
	case "sha256":
		return sha256.New(), nil
	case "sha512":
		return sha512.New(), nil
	default:
		return nil, fmt.Errorf("不支持的哈希算法 %q", algo)
	}
}

// clearChecksumCaches 清除某主文件对应的全部校验和伴随缓存（-SNAPSHOT 覆盖后调用，
// 防止后续 .sha1/.md5/.sha256/.sha512 请求返回覆盖前的旧哈希）。
func clearChecksumCaches(absPath string) {
	for ext := range maven.ChecksumAlgos {
		_ = os.Remove(absPath + ext)
	}
}

// isMavenVersionDir 判断 dir 是否为一个已镜像的 Maven 版本目录：
// 直接包含至少一个非目录、非校验缓存/临时文件的真实构件文件。
func isMavenVersionDir(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() && !maven.IsCacheOrTemp(e.Name()) {
			return true
		}
	}
	return false
}

// listMavenArtifactVersions 返回指定构件下全部已镜像的版本子目录名（版本升序）。
func (s *Server) listMavenArtifactVersions(groupID, artifactID string) []string {
	dir := filepath.Join(s.cfg.Root, "maven", filepath.FromSlash(maven.GroupToPath(groupID)), artifactID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var vers []string
	for _, e := range entries {
		if !e.IsDir() || !maven.ValidVersion(e.Name()) {
			continue
		}
		if isMavenVersionDir(filepath.Join(dir, e.Name())) {
			vers = append(vers, e.Name())
		}
	}
	sort.Slice(vers, func(i, j int) bool { return maven.CompareVersion(vers[i], vers[j]) < 0 })
	return vers
}

// mavenRow 是 Maven 构件浏览页与首页统计的一行数据。
type mavenRow struct {
	Coord    string // groupId:artifactId
	Versions int    // 版本数
	Count    int    // 文件总数
	Size     int64  // 总字节数
}

// listMavenArtifacts 递归发现 maven/ 下的全部构件（groupId:artifactId）及统计。
//
// 当目录 D 的直接子目录中包含至少一个版本目录（内含真实构件文件）时，D 即
// 识别为一个构件；同时继续递归 D 下的其余非版本子目录，确保 org.foo:bar 与
// 嵌套其下的 org.foo.bar:baz 并存时两者都能被完整发现。
//
//	@return []mavenRow 按坐标排序的构件列表。
//	@return error maven/ 目录读取失败时的错误。
func (s *Server) listMavenArtifacts() ([]mavenRow, error) {
	base := filepath.Join(s.cfg.Root, "maven")
	var rows []mavenRow
	var walk func(dir string)
	walk = func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		var verCount, fileCount int
		var totalSize int64
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			sub := filepath.Join(dir, e.Name())
			if maven.ValidVersion(e.Name()) && isMavenVersionDir(sub) {
				verCount++
				files, err := os.ReadDir(sub)
				if err == nil {
					for _, fe := range files {
						if fe.IsDir() || maven.IsCacheOrTemp(fe.Name()) {
							continue
						}
						if info, err := fe.Info(); err == nil {
							fileCount++
							totalSize += info.Size()
						}
					}
				}
				continue
			}
			walk(sub)
		}
		if verCount > 0 {
			rel, err := filepath.Rel(base, dir)
			if err != nil {
				return
			}
			segs := strings.Split(filepath.ToSlash(rel), "/")
			if len(segs) < 2 {
				return
			}
			groupID := strings.Join(segs[:len(segs)-1], ".")
			artifactID := segs[len(segs)-1]
			if !maven.ValidGroupID(groupID) || !maven.ValidArtifactID(artifactID) {
				return
			}
			rows = append(rows, mavenRow{
				Coord:    groupID + ":" + artifactID,
				Versions: verCount,
				Count:    fileCount,
				Size:     totalSize,
			})
		}
	}
	walk(base)
	sort.Slice(rows, func(i, j int) bool { return rows[i].Coord < rows[j].Coord })
	return rows, nil
}

// handleMavenBrowse 渲染 Maven 构件浏览列表页。
func (s *Server) handleMavenBrowse(w http.ResponseWriter, r *http.Request) {
	rows, err := s.listMavenArtifacts()
	if err != nil {
		http.Error(w, "读取 maven 目录失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, mavenBrowseTpl, map[string]any{"Rows": rows, "Host": r.Host, "Msg": r.URL.Query().Get("msg")})
}

// handleMavenPkgPage 渲染单个 Maven 构件（groupId:artifactId）的详情页，
// 按版本号降序展示各版本的全部构件文件与下载链接。
func (s *Server) handleMavenPkgPage(w http.ResponseWriter, r *http.Request, coord string) {
	groupID, artifactID, ok := maven.ValidCoord(coord)
	if !ok {
		http.NotFound(w, r)
		return
	}
	vers := s.listMavenArtifactVersions(groupID, artifactID)
	if len(vers) == 0 {
		s.mavenNotFound(w, r)
		return
	}
	// 详情页按版本降序展示（最新版在最上）
	sort.Slice(vers, func(i, j int) bool { return maven.CompareVersion(vers[i], vers[j]) > 0 })

	type fileRow struct {
		Version string
		Name    string
		SHA256  string
		Size    int64
	}
	var files []fileRow
	gPath := maven.GroupToPath(groupID)
	for _, ver := range vers {
		dir := filepath.Join(s.cfg.Root, "maven", filepath.FromSlash(gPath), artifactID, ver)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		var names []string
		for _, e := range entries {
			if !e.IsDir() && !maven.IsCacheOrTemp(e.Name()) {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			p := filepath.Join(dir, name)
			info, err := os.Stat(p)
			if err != nil {
				continue
			}
			sum, _ := s.fileSHA256(p)
			files = append(files, fileRow{Version: ver, Name: name, SHA256: sum, Size: info.Size()})
		}
	}
	s.render(w, r, mavenPkgTpl, map[string]any{
		"Coord":      coord,
		"GroupID":    groupID,
		"ArtifactID": artifactID,
		"GroupPath":  gPath,
		"Latest":     vers[0],
		"Files":      files,
	})
}
