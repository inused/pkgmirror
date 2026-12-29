package client

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"pkgmirror/internal/manifest"
	"pkgmirror/internal/maven"
)

// ResolveMavenRepoURL 按三级来源合成上游 Maven 仓库地址：
// 命令行 --maven-repo > client.toml maven-repo > MAVEN_REPO_URL 环境变量 > Maven Central。
//
//	@param explicit string 命令行参数值，可为空。
//	@param fromConfig string 配置文件值，可为空。
//	@return string 实际使用的仓库根地址（无尾斜杠）。
func ResolveMavenRepoURL(explicit, fromConfig string) string {
	for _, v := range []string{explicit, fromConfig, os.Getenv("MAVEN_REPO_URL")} {
		if v = strings.TrimRight(strings.TrimSpace(v), "/"); v != "" {
			return v
		}
	}
	return maven.DefaultRepoURL
}

// DownloadMavenOptions 是 download maven 子命令的输入。
type DownloadMavenOptions struct {
	DownloadCommon
	// Coords 是命令行传入的 Maven 坐标列表（g:a[:v[:packaging[:classifier]]]）。
	Coords []maven.CoordSpec
	// PomFile 是 -r 指定的项目 pom.xml 路径（调用外网 mvn dependency:go-offline）。
	PomFile string
	// FromRepo 是 --from-repo 指定的本地 Maven 2 仓库目录（免 mvn 直接批量收录）。
	FromRepo string
	// NoDeps 为 true 时命令行坐标跳过 mvn 依赖解析，直接从上游 HTTP 拉取单构件。
	NoDeps bool
	// Sources 为 true 时（默认）自动探测并下载 -sources.jar（404 静默跳过）。
	Sources bool
	// Javadoc 为 true 时（默认）自动探测并下载 -javadoc.jar（404 静默跳过）。
	Javadoc bool
}

// RunDownloadMaven 执行 download maven：
//   - --from-repo：直接扫描本地 Maven 2 目录批量搬运到 downloads/maven/；
//   - -r pom.xml：在隔离本地仓库调用外网 mvn dependency:go-offline 全量收录（含插件）；
//   - 命令行坐标 + --no-deps：免 mvn 直接从上游拉取 .pom 与主构件；
//   - 命令行坐标（默认）：调外网 mvn 解析依赖树并沿 .pom 追溯 parent/BOM 精准收录
//     （不混入 maven-dependency-plugin 自身的插件依赖）。
//
//	@param opts DownloadMavenOptions 已解析的选项。
//	@return error 任何环节失败的原因。
func RunDownloadMaven(opts DownloadMavenOptions) error {
	modeCount := 0
	if opts.FromRepo != "" {
		modeCount++
	}
	if opts.PomFile != "" {
		modeCount++
	}
	if len(opts.Coords) > 0 {
		modeCount++
	}
	if modeCount == 0 {
		return fmt.Errorf("请指定坐标（如 org.apache.commons:commons-lang3:3.14.0）、-r pom.xml 或 --from-repo <本地仓库目录>")
	}
	if modeCount > 1 {
		return fmt.Errorf("命令行坐标、-r pom.xml 与 --from-repo 三种模式互斥，请每次只选用一种")
	}

	repoURL := strings.TrimRight(opts.MavenRepoURL, "/")
	if repoURL == "" {
		repoURL = maven.DefaultRepoURL
	}
	mf := newManifest(opts.Version)

	// 模式 1：本地仓库目录直接收录（免 mvn、不联网）
	if opts.FromRepo != "" {
		files, err := maven.ScanLocalRepo(opts.FromRepo)
		if err != nil {
			return err
		}
		if len(files) == 0 {
			return fmt.Errorf("目录 %s 下未找到可收录的 Maven 构件", opts.FromRepo)
		}
		log.Printf("从本地仓库 %s 扫描到 %d 个 Maven 文件", opts.FromRepo, len(files))
		if err := importMavenFiles(files, opts.OutDir, &mf); err != nil {
			return err
		}
		return saveManifest(opts.OutDir, mf)
	}

	ctx := context.Background()
	client, err := newHTTPClient(opts.Proxy, httpTimeout)
	if err != nil {
		return err
	}

	// 模式 2：命令行坐标 + --no-deps（免 mvn 纯 HTTP 直拉）
	if len(opts.Coords) > 0 && opts.NoDeps {
		var fetchedGAVs []maven.GAV
		for i, c := range opts.Coords {
			ver := c.Version
			if ver == "" {
				ver, err = resolveLatestMavenVersion(ctx, client, repoURL, c.GroupID, c.ArtifactID)
				if err != nil {
					return err
				}
				log.Printf("%s: 最新版本 → %s", c.Coord(), ver)
			}
			log.Printf("[%d/%d] 直拉 %s:%s", i+1, len(opts.Coords), c.Coord(), ver)
			hasMain, err := fetchMavenDirectOne(ctx, client, repoURL, opts.OutDir, maven.CoordSpec{
				GroupID: c.GroupID, ArtifactID: c.ArtifactID, Version: ver,
				Packaging: c.Packaging, Classifier: c.Classifier,
			}, &mf)
			if err != nil {
				return err
			}
			if hasMain && c.Classifier == "" {
				fetchedGAVs = append(fetchedGAVs, maven.GAV{GroupID: c.GroupID, ArtifactID: c.ArtifactID, Version: ver})
			}
		}
		if opts.Sources || opts.Javadoc {
			fetchMavenExtras(ctx, client, repoURL, opts.OutDir, fetchedGAVs, opts.Sources, opts.Javadoc, &mf)
		}
		return saveManifest(opts.OutDir, mf)
	}

	// 模式 3 & 4：调用外网 mvn 解析到隔离本地仓库
	if _, err := exec.LookPath("mvn"); err != nil {
		return fmt.Errorf("未找到 mvn；请安装 Maven，或加 --no-deps 免 mvn 直拉单构件，或用 --from-repo 直接收录本地仓库目录")
	}
	if opts.PomFile != "" {
		return runMavenFromPom(ctx, client, repoURL, opts, &mf)
	}
	return runMavenCoordsWithMvn(ctx, client, repoURL, opts, &mf)
}

// runMavenFromPom 在隔离本地仓库下对项目 pom.xml 执行 mvn dependency:go-offline
// 并全量收录全部依赖与构建插件。
func runMavenFromPom(ctx context.Context, client *http.Client, repoURL string, opts DownloadMavenOptions, mf *manifest.Manifest) error {
	absPom, err := filepath.Abs(opts.PomFile)
	if err != nil {
		return err
	}
	if _, err := os.Stat(absPom); err != nil {
		return fmt.Errorf("读取 pom.xml 失败: %w", err)
	}
	tmpDir, err := os.MkdirTemp("", "pkgmirror-mvn-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	tmpRepo := filepath.Join(tmpDir, "repo")
	settingsPath := filepath.Join(tmpDir, "settings.xml")
	if err := writeTempMavenSettings(settingsPath, repoURL, opts.Proxy); err != nil {
		return err
	}

	log.Printf("调用 mvn dependency:go-offline 解析 %s（隔离仓库）", absPom)
	cmd := exec.CommandContext(ctx, "mvn", "-B", "-f", absPom, "-s", settingsPath, "-Dmaven.repo.local="+tmpRepo, "dependency:go-offline")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mvn dependency:go-offline 失败（若是多模块互依赖项目，请先在外网执行 mvn package -Dmaven.repo.local=/tmp/m2 -DskipTests，再用 pkgmirror download maven --from-repo /tmp/m2 搬运）: %w\n%s", err, trimMvnOutput(out))
	}

	files, err := maven.ScanLocalRepo(tmpRepo)
	if err != nil {
		return err
	}
	log.Printf("go-offline 收录到 %d 个 Maven 文件（含依赖与插件）", len(files))
	if err := importMavenFiles(files, opts.OutDir, mf); err != nil {
		return err
	}
	if opts.Sources || opts.Javadoc {
		fetchMavenExtras(ctx, client, repoURL, opts.OutDir, jarGAVsOf(files), opts.Sources, opts.Javadoc, mf)
	}
	return saveManifest(opts.OutDir, *mf)
}

// runMavenCoordsWithMvn 为命令行坐标生成临时 pom.xml，调外网 mvn 解析传递依赖，
// 再沿 .pom 追溯 parent 与 import BOM，精准收录依赖闭包（剔除 maven-dependency-plugin
// 自身的插件依赖噪音）。
func runMavenCoordsWithMvn(ctx context.Context, client *http.Client, repoURL string, opts DownloadMavenOptions, mf *manifest.Manifest) error {
	resolved := make([]maven.CoordSpec, 0, len(opts.Coords))
	for _, c := range opts.Coords {
		if c.Version == "" {
			ver, err := resolveLatestMavenVersion(ctx, client, repoURL, c.GroupID, c.ArtifactID)
			if err != nil {
				return err
			}
			log.Printf("%s: 最新版本 → %s", c.Coord(), ver)
			c.Version = ver
		}
		resolved = append(resolved, c)
	}

	tmpDir, err := os.MkdirTemp("", "pkgmirror-mvn-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	tmpRepo := filepath.Join(tmpDir, "repo")
	settingsPath := filepath.Join(tmpDir, "settings.xml")
	if err := writeTempMavenSettings(settingsPath, repoURL, opts.Proxy); err != nil {
		return err
	}
	pomPath := filepath.Join(tmpDir, "pom.xml")
	if err := writeTempCoordPOM(pomPath, resolved); err != nil {
		return err
	}
	listPath := filepath.Join(tmpDir, "deps.txt")

	log.Printf("调用 mvn dependency:list 解析 %d 个坐标的传递依赖", len(resolved))
	cmd := exec.CommandContext(ctx, "mvn", "-B", "-f", pomPath, "-s", settingsPath,
		"-Dmaven.repo.local="+tmpRepo, "dependency:list", "-DoutputFile="+listPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mvn dependency:list 失败（可改用 --no-deps 免 mvn 直拉单构件）: %w\n%s", err, trimMvnOutput(out))
	}

	listData, err := os.ReadFile(listPath)
	if err != nil {
		return fmt.Errorf("读取 mvn 依赖清单失败: %w", err)
	}
	wanted := map[maven.GAV]bool{}
	for _, c := range resolved {
		wanted[maven.GAV{GroupID: c.GroupID, ArtifactID: c.ArtifactID, Version: c.Version}] = true
	}
	for _, gav := range parseMvnDepList(string(listData)) {
		wanted[gav] = true
	}
	// 沿 tmpRepo 中已下载的 .pom 递归追溯 <parent> 与 import BOM，防止内网构建缺父 POM
	expandParentAndBOMs(tmpRepo, wanted)

	allFiles, err := maven.ScanLocalRepo(tmpRepo)
	if err != nil {
		return err
	}
	var kept []maven.RepoFile
	for _, f := range allFiles {
		if wanted[maven.GAV{GroupID: f.GroupID, ArtifactID: f.ArtifactID, Version: f.Version}] {
			kept = append(kept, f)
		}
	}
	if len(kept) == 0 {
		return fmt.Errorf("解析完成但未在隔离仓库中找到匹配文件")
	}
	log.Printf("依赖闭包共 %d 个构件版本，收录 %d 个文件（已排除 Maven 自身插件）", len(wanted), len(kept))
	if err := importMavenFiles(kept, opts.OutDir, mf); err != nil {
		return err
	}
	if opts.Sources || opts.Javadoc {
		fetchMavenExtras(ctx, client, repoURL, opts.OutDir, jarGAVsOf(kept), opts.Sources, opts.Javadoc, mf)
	}
	return saveManifest(opts.OutDir, *mf)
}

// expandParentAndBOMs 从隔离仓库中读取 wanted 集合里每个 GAV 的 .pom，递归把
// 它的 <parent> 与 <dependencyManagement> import BOM 加入 wanted。
func expandParentAndBOMs(repoDir string, wanted map[maven.GAV]bool) {
	queue := make([]maven.GAV, 0, len(wanted))
	for g := range wanted {
		queue = append(queue, g)
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		vdir := filepath.Join(repoDir, filepath.FromSlash(maven.GroupToPath(cur.GroupID)), cur.ArtifactID, cur.Version)
		entries, err := os.ReadDir(vdir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".pom") {
				continue
			}
			f, err := os.Open(filepath.Join(vdir, e.Name()))
			if err != nil {
				continue
			}
			pom, err := maven.ParsePOM(f)
			f.Close()
			if err != nil {
				continue
			}
			enqueue := func(g maven.GAV) {
				if maven.ValidGroupID(g.GroupID) && maven.ValidArtifactID(g.ArtifactID) && maven.ValidVersion(g.Version) && !wanted[g] {
					wanted[g] = true
					queue = append(queue, g)
				}
			}
			if pom.Parent != nil {
				enqueue(*pom.Parent)
			}
			for _, b := range pom.ImportedBOMs {
				enqueue(b)
			}
		}
	}
}

// parseMvnDepList 解析 mvn dependency:list 输出文件，提取全部依赖 GAV。
//
// 兼容 5 段（groupId:artifactId:type:version:scope）与 6 段带 classifier
// （groupId:artifactId:type:classifier:version:scope）以及尾端 JPMS
// " -- module ..." 标注。
func parseMvnDepList(content string) []maven.GAV {
	seen := map[maven.GAV]bool{}
	var out []maven.GAV
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "The following") || line == "none" {
			continue
		}
		// 去掉 Java 9+ 模块标注后缀（如 " -- module org.apache.commons.lang3"）
		if i := strings.Index(line, " -- "); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		parts := strings.Split(fields[0], ":")
		var g, a, v string
		switch len(parts) {
		case 5:
			g, a, v = parts[0], parts[1], parts[3]
		case 6:
			g, a, v = parts[0], parts[1], parts[4]
		default:
			continue
		}
		if !maven.ValidGroupID(g) || !maven.ValidArtifactID(a) || !maven.ValidVersion(v) {
			continue
		}
		gav := maven.GAV{GroupID: g, ArtifactID: a, Version: v}
		if !seen[gav] {
			seen[gav] = true
			out = append(out, gav)
		}
	}
	return out
}

// writeTempMavenSettings 为外网 mvn 生成隔离的 settings.xml（指向指定上游
// 仓库并在配置了代理或代理环境变量时写入 <proxies>）。
func writeTempMavenSettings(path, repoURL, explicitProxy string) error {
	proxyStr := explicitProxy
	if proxyStr == "" {
		proxyStr = firstNonEmptyEnv("HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy")
	}
	var proxyXML string
	if proxyStr != "" {
		if u, err := url.Parse(proxyStr); err == nil && u.Hostname() != "" {
			port := u.Port()
			if port == "" {
				if u.Scheme == "https" {
					port = "443"
				} else {
					port = "80"
				}
			}
			var authXML string
			if u.User != nil {
				user := xmlEscape(u.User.Username())
				pass, _ := u.User.Password()
				authXML = fmt.Sprintf("\n      <username>%s</username>\n      <password>%s</password>", user, xmlEscape(pass))
			}
			// 同时给 http 与 https 写代理条目，确保仓库 URL 无论协议都走代理
			for i, p := range []string{"http", "https"} {
				proxyXML += fmt.Sprintf(`    <proxy>
      <id>pkgmirror-proxy-%d</id>
      <active>true</active>
      <protocol>%s</protocol>
      <host>%s</host>
      <port>%s</port>%s
    </proxy>
`, i+1, p, xmlEscape(u.Hostname()), xmlEscape(port), authXML)
			}
		}
	}
	var b bytes.Buffer
	b.WriteString("<settings>\n")
	if proxyXML != "" {
		b.WriteString("  <proxies>\n")
		b.WriteString(proxyXML)
		b.WriteString("  </proxies>\n")
	}
	fmt.Fprintf(&b, `  <mirrors>
    <mirror>
      <id>pkgmirror-upstream</id>
      <mirrorOf>*</mirrorOf>
      <url>%s</url>
    </mirror>
  </mirrors>
  <profiles>
    <profile>
      <id>pkgmirror-upstream</id>
      <repositories>
        <repository>
          <id>pkgmirror-upstream</id>
          <url>%s</url>
          <releases><enabled>true</enabled></releases>
          <snapshots><enabled>true</enabled></snapshots>
        </repository>
      </repositories>
    </profile>
  </profiles>
  <activeProfiles>
    <activeProfile>pkgmirror-upstream</activeProfile>
  </activeProfiles>
</settings>
`, xmlEscape(repoURL), xmlEscape(repoURL))
	return os.WriteFile(path, b.Bytes(), 0o644)
}

func firstNonEmptyEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

// writeTempCoordPOM 为命令行坐标生成极简临时 pom.xml。
func writeTempCoordPOM(path string, coords []maven.CoordSpec) error {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0">
  <modelVersion>4.0.0</modelVersion>
  <groupId>pkgmirror.tmp</groupId>
  <artifactId>resolver</artifactId>
  <version>1.0.0</version>
  <dependencies>
`)
	for _, c := range coords {
		fmt.Fprintf(&b, "    <dependency>\n      <groupId>%s</groupId>\n      <artifactId>%s</artifactId>\n      <version>%s</version>\n",
			xmlEscape(c.GroupID), xmlEscape(c.ArtifactID), xmlEscape(c.Version))
		if c.Packaging != "" {
			fmt.Fprintf(&b, "      <type>%s</type>\n", xmlEscape(c.Packaging))
		}
		if c.Classifier != "" {
			fmt.Fprintf(&b, "      <classifier>%s</classifier>\n", xmlEscape(c.Classifier))
		}
		b.WriteString("    </dependency>\n")
	}
	b.WriteString("  </dependencies>\n</project>\n")
	return os.WriteFile(path, b.Bytes(), 0o644)
}

// resolveLatestMavenVersion 查询上游 artifact 级 maven-metadata.xml 获取最新稳定版本。
func resolveLatestMavenVersion(ctx context.Context, client *http.Client, repoURL, groupID, artifactID string) (string, error) {
	u := fmt.Sprintf("%s/%s/%s/maven-metadata.xml", repoURL, maven.GroupToPath(groupID), artifactID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "pkgmirror/"+PkgMirrorUAVersion)
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("查询 %s:%s 元数据失败: %w", groupID, artifactID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("查询 %s:%s 元数据返回 %s", groupID, artifactID, resp.Status)
	}
	m, err := maven.ParseMetadata(resp.Body)
	if err != nil {
		return "", err
	}
	ver := maven.LatestFromMetadata(m)
	if ver == "" {
		return "", fmt.Errorf("%s:%s 的 maven-metadata.xml 中没有可用版本", groupID, artifactID)
	}
	return ver, nil
}

// fetchMavenDirectOne 免 mvn 直接从上游仓库拉取单个坐标的 .pom 与主构件
// （支持 Release 与带时间戳/非时间戳 -SNAPSHOT）。返回是否存在独立主构件（非纯 pom）。
func fetchMavenDirectOne(ctx context.Context, client *http.Client, repoURL, outDir string, c maven.CoordSpec, mf *manifest.Manifest) (bool, error) {
	gPath := maven.GroupToPath(c.GroupID)
	verBase := fmt.Sprintf("%s/%s/%s/%s", repoURL, gPath, c.ArtifactID, c.Version)
	destDir := filepath.Join(outDir, "maven", filepath.FromSlash(gPath), c.ArtifactID, c.Version)

	// 文件名版本段：Release 为 version 原样；带时间戳 -SNAPSHOT 为 base-timestamp-build
	fileVer := c.Version
	if maven.IsSnapshot(c.Version) {
		metaDest := filepath.Join(destDir, "maven-metadata.xml")
		if ok, err := fetchMavenFileOptional(ctx, client, verBase+"/maven-metadata.xml", metaDest, outDir, mf); err != nil {
			return false, err
		} else if ok {
			if f, err := os.Open(metaDest); err == nil {
				if m, err := maven.ParseMetadata(f); err == nil && m.Versioning.Snapshot != nil && m.Versioning.Snapshot.Timestamp != "" && m.Versioning.Snapshot.BuildNumber > 0 {
					baseVer := strings.TrimSuffix(c.Version, "-SNAPSHOT")
					fileVer = fmt.Sprintf("%s-%s-%d", baseVer, m.Versioning.Snapshot.Timestamp, m.Versioning.Snapshot.BuildNumber)
				}
				f.Close()
			}
		}
	}

	pomName := fmt.Sprintf("%s-%s.pom", c.ArtifactID, fileVer)
	pomDest := filepath.Join(destDir, pomName)
	if err := fetchMavenFileRequired(ctx, client, verBase+"/"+pomName, pomDest, outDir, mf); err != nil {
		return false, err
	}

	packaging := c.Packaging
	if packaging == "" {
		if f, err := os.Open(pomDest); err == nil {
			if pom, err := maven.ParsePOM(f); err == nil {
				packaging = pom.Packaging
			}
			f.Close()
		}
	}
	ext := maven.PackagingExt(packaging)
	if ext == "" {
		return false, nil
	}
	mainName := fmt.Sprintf("%s-%s.%s", c.ArtifactID, fileVer, ext)
	if c.Classifier != "" {
		mainName = fmt.Sprintf("%s-%s-%s.%s", c.ArtifactID, fileVer, c.Classifier, ext)
	}
	if err := fetchMavenFileRequired(ctx, client, verBase+"/"+mainName, filepath.Join(destDir, mainName), outDir, mf); err != nil {
		return false, err
	}
	return true, nil
}

// fetchMavenExtras 按开关探测下载已收录 jar 构件的 -sources.jar 与 -javadoc.jar；
// 404 时静默跳过，本地已存在时直接跳过网络请求。
func fetchMavenExtras(ctx context.Context, client *http.Client, repoURL, outDir string, gavs []maven.GAV, wantSources, wantJavadoc bool, mf *manifest.Manifest) {
	var classifiers []string
	if wantSources {
		classifiers = append(classifiers, "sources")
	}
	if wantJavadoc {
		classifiers = append(classifiers, "javadoc")
	}
	if len(classifiers) == 0 || len(gavs) == 0 {
		return
	}
	var added int
	for _, g := range gavs {
		if maven.IsSnapshot(g.Version) {
			// SNAPSHOT 时间戳文件名随每次构建变化，非固定名探测易误判，仅依赖本地已有文件
			continue
		}
		gPath := maven.GroupToPath(g.GroupID)
		verBase := fmt.Sprintf("%s/%s/%s/%s", repoURL, gPath, g.ArtifactID, g.Version)
		destDir := filepath.Join(outDir, "maven", filepath.FromSlash(gPath), g.ArtifactID, g.Version)
		for _, cls := range classifiers {
			name := fmt.Sprintf("%s-%s-%s.jar", g.ArtifactID, g.Version, cls)
			dest := filepath.Join(destDir, name)
			if _, err := os.Stat(dest); err == nil {
				continue
			}
			ok, err := fetchMavenFileOptional(ctx, client, verBase+"/"+name, dest, outDir, mf)
			if err != nil {
				log.Printf("  警告: 探测 %s 失败（已跳过）: %v", name, err)
				continue
			}
			if ok {
				added++
			}
		}
	}
	if added > 0 {
		log.Printf("附带下载 %d 个 sources / javadoc 文件", added)
	}
}

// fetchMavenFileRequired 下载必需的 Maven 文件，按上游 .sha1 校验（无 .sha1 时
// 直接落盘并计算 sha256 写入清单）。
func fetchMavenFileRequired(ctx context.Context, client *http.Client, rawURL, dest, outDir string, mf *manifest.Manifest) error {
	wantSHA1 := fetchOptionalSHA1(ctx, client, rawURL+".sha1")
	if wantSHA1 != "" {
		if got, err := fileSHA1(dest); err == nil && got == wantSHA1 {
			log.Printf("  已存在，跳过: %s", filepath.Base(dest))
			return recordMavenLocal(dest, outDir, mf)
		}
	}
	if _, err := downloadTo(ctx, client, rawURL, dest, ""); err != nil {
		return err
	}
	if wantSHA1 != "" {
		got, err := fileSHA1(dest)
		if err != nil {
			return err
		}
		if got != wantSHA1 {
			os.Remove(dest)
			return fmt.Errorf("%s sha1 校验失败: 期望 %s 实际 %s", filepath.Base(dest), wantSHA1, got)
		}
	}
	return recordMavenLocal(dest, outDir, mf)
}

// fetchMavenFileOptional 探测下载可选文件（如 -sources.jar、-javadoc.jar 或
// SNAPSHOT metadata）：404/403 返回 (false, nil)，200 则校验落盘并登记清单。
func fetchMavenFileOptional(ctx context.Context, client *http.Client, rawURL, dest, outDir string, mf *manifest.Manifest) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", "pkgmirror/"+PkgMirrorUAVersion)
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("下载 %s 返回 %s", rawURL, resp.Status)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".part-*")
	if err != nil {
		return false, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	h1 := sha1.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h1), resp.Body); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if wantSHA1 := fetchOptionalSHA1(ctx, client, rawURL+".sha1"); wantSHA1 != "" {
		got := hex.EncodeToString(h1.Sum(nil))
		if got != wantSHA1 {
			return false, fmt.Errorf("%s sha1 校验失败: 期望 %s 实际 %s", filepath.Base(dest), wantSHA1, got)
		}
	}
	if err := os.Rename(tmpName, dest); err != nil {
		return false, err
	}
	if err := recordMavenLocal(dest, outDir, mf); err != nil {
		return false, err
	}
	return true, nil
}

// fetchOptionalSHA1 尝试从上游拉取 .sha1 伴随文件；失败或格式不是 40 位 hex 时返回空串。
func fetchOptionalSHA1(ctx context.Context, client *http.Client, sha1URL string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sha1URL, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", "pkgmirror/"+PkgMirrorUAVersion)
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	if err != nil {
		return ""
	}
	fields := strings.Fields(strings.TrimSpace(string(data)))
	if len(fields) == 0 || len(fields[0]) != 40 {
		return ""
	}
	if _, err := hex.DecodeString(fields[0]); err != nil {
		return ""
	}
	return strings.ToLower(fields[0])
}

func fileSHA1(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha1.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// recordMavenLocal 将已落盘的 downloads/maven/... 文件登记到 manifest。
func recordMavenLocal(dest, outDir string, mf *manifest.Manifest) error {
	rel := relPath(dest, outDir)
	for _, f := range mf.Files {
		if f.Path == rel {
			return nil
		}
	}
	sum, size, err := fileHashAndSize(dest)
	if err != nil {
		return err
	}
	segs := strings.Split(strings.TrimPrefix(rel, "maven/"), "/")
	if len(segs) < 4 {
		return fmt.Errorf("maven 相对路径 %q 段数不足", rel)
	}
	mf.Files = append(mf.Files, manifest.File{
		Type:     "maven",
		Name:     strings.Join(segs[:len(segs)-3], ".") + ":" + segs[len(segs)-3],
		Tag:      segs[len(segs)-2],
		Filename: segs[len(segs)-1],
		Path:     rel,
		SHA256:   sum,
		Size:     size,
	})
	return nil
}

// importMavenFiles 将扫描出的本地 Maven 构件拷贝进 outDir/maven/ 并登记清单。
func importMavenFiles(files []maven.RepoFile, outDir string, mf *manifest.Manifest) error {
	seen := map[string]bool{}
	for _, f := range mf.Files {
		seen[f.Path] = true
	}
	for _, rf := range files {
		dest := filepath.Join(outDir, "maven", filepath.FromSlash(rf.RelPath()))
		sum, size, err := copyFileIfChanged(rf.SourcePath, dest)
		if err != nil {
			return err
		}
		rel := "maven/" + rf.RelPath()
		if seen[rel] {
			continue
		}
		seen[rel] = true
		mf.Files = append(mf.Files, manifest.File{
			Type:     "maven",
			Name:     rf.Coord(),
			Tag:      rf.Version,
			Filename: rf.Filename,
			Path:     rel,
			SHA256:   sum,
			Size:     size,
		})
	}
	return nil
}

// jarGAVsOf 从已收录文件中提取包含主 .jar 构件的 GAV 列表（供探测 sources/javadoc）。
func jarGAVsOf(files []maven.RepoFile) []maven.GAV {
	seen := map[maven.GAV]bool{}
	var out []maven.GAV
	for _, f := range files {
		want := f.ArtifactID + "-" + f.Version + ".jar"
		if f.Filename != want {
			continue
		}
		g := maven.GAV{GroupID: f.GroupID, ArtifactID: f.ArtifactID, Version: f.Version}
		if !seen[g] {
			seen[g] = true
			out = append(out, g)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].GroupID != out[j].GroupID {
			return out[i].GroupID < out[j].GroupID
		}
		if out[i].ArtifactID != out[j].ArtifactID {
			return out[i].ArtifactID < out[j].ArtifactID
		}
		return out[i].Version < out[j].Version
	})
	return out
}

// trimMvnOutput 截取 mvn 失败日志末尾最多 40 行，避免刷屏。
func trimMvnOutput(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) <= 40 {
		return strings.Join(lines, "\n")
	}
	return "...（已省略前 " + strconv.Itoa(len(lines)-40) + " 行）\n" + strings.Join(lines[len(lines)-40:], "\n")
}
