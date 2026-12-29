// Package jdk 实现 JDK 安装包镜像的元数据解析、版本筛选、通用文件名版本
// 识别与本地手工目录扫描，供下载客户端（download jdk）与服务端（/mirror/jdk/
// 与 /browse/jdk/）共用。
//
// 自动下载使用 Eclipse Adoptium（Temurin）官方 API v3，归档按 flat 布局
// 存放（同 golang 镜像），内网通过浏览页下载解压配 JAVA_HOME 或 mise link；
// 同时支持从任意本地目录收录手工下载的其他厂商 JDK 归档（Oracle、Corretto、
// Zulu、GraalVM 等），文件名能识别版本则展示版本，识别不出也照常分发与按文件名删除。
package jdk

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// DefaultAPIBase 是 Eclipse Adoptium 官方 API v3 根地址。
const DefaultAPIBase = "https://api.adoptium.net/v3"

// Release 是 Adoptium feature_releases API 返回的一个发布条目。
type Release struct {
	// ReleaseName 是发布标签（如 "jdk-21.0.5+11" 或 "jdk8u432-b06"）。
	ReleaseName string `json:"release_name"`
	// VersionData 是结构化的版本字段。
	VersionData VersionData `json:"version_data"`
	// Binaries 是该版本各平台/架构的产物列表。
	Binaries []Binary `json:"binaries"`
}

// VersionData 是 Adoptium 发布条目的版本数据。
type VersionData struct {
	Major          int    `json:"major"`
	Minor          int    `json:"minor"`
	Security       int    `json:"security"`
	Patch          int    `json:"patch"`
	Semver         string `json:"semver"`
	OpenJDKVersion string `json:"openjdk_version"`
}

// Binary 是 Adoptium 发布条目中的单个平台产物。
type Binary struct {
	OS           string  `json:"os"`
	Architecture string  `json:"architecture"`
	ImageType    string  `json:"image_type"`
	JVMImpl      string  `json:"jvm_impl"`
	Package      Package `json:"package"`
}

// Package 是单个可下载归档的元信息。
type Package struct {
	Name     string `json:"name"`
	Link     string `json:"link"`
	Checksum string `json:"checksum"`
	Size     int64  `json:"size"`
}

// File 是筛选后待下载的 JDK 归档条目。
type File struct {
	Version  string // 展示与排序用版本号（如 "21.0.5" 或 "8u432"）
	Filename string // 归档文件名
	URL      string // 原始下载直链（通常位于 GitHub Releases）
	SHA256   string // 官方 SHA-256（十六进制小写）
	Size     int64  // 文件字节数
	OS       string // Adoptium os 字段（linux/mac/windows）
	Arch     string // Adoptium architecture 字段（x64/aarch64）
}

// Spec 是一个目标 JDK 版本规格。Minor/Security 为 -1 表示不限（取最新 GA）。
type Spec struct {
	Major    int
	Minor    int
	Security int
}

// String 返回人类可读的版本规格描述（如 "21"、"21.0.5"、"8u432"）。
func (s Spec) String() string {
	if s.Major == 8 && s.Security >= 0 && s.Minor <= 0 {
		return fmt.Sprintf("8u%d", s.Security)
	}
	if s.Minor < 0 {
		return strconv.Itoa(s.Major)
	}
	if s.Security < 0 {
		return fmt.Sprintf("%d.%d", s.Major, s.Minor)
	}
	return fmt.Sprintf("%d.%d.%d", s.Major, s.Minor, s.Security)
}

// spec8uRe 匹配 "8u432" 或 "1.8.0_432" 形式的 JDK 8 版本写法。
var (
	spec8uRe  = regexp.MustCompile(`^8u(\d+)$`)
	spec18Re  = regexp.MustCompile(`^1\.8(?:\.0(?:_(\d+))?)?$`)
	fileRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)
)

// ParseSpec 解析 JDK 版本参数。
//
// 支持形式：
//   - "21" / "17" / "8"：该主版本最新 GA
//   - "21.0" / "21.0.5"：匹配对应 minor / security 版本
//   - "8u432" / "1.8.0_432" / "1.8"：JDK 8 传统写法
//
//	@param s string 版本串。
//	@return Spec 解析后的规格。
//	@return error 格式非法时的错误。
func ParseSpec(s string) (Spec, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Spec{}, fmt.Errorf("JDK 版本不能为空")
	}
	if m := spec8uRe.FindStringSubmatch(s); m != nil {
		sec, _ := strconv.Atoi(m[1])
		return Spec{Major: 8, Minor: 0, Security: sec}, nil
	}
	if m := spec18Re.FindStringSubmatch(s); m != nil {
		sec := -1
		if m[1] != "" {
			sec, _ = strconv.Atoi(m[1])
		}
		return Spec{Major: 8, Minor: 0, Security: sec}, nil
	}
	parts := strings.Split(s, ".")
	if len(parts) > 3 {
		return Spec{}, fmt.Errorf("JDK 版本 %q 应形如 21、21.0.5 或 8u432", s)
	}
	nums := []int{-1, -1, -1}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return Spec{}, fmt.Errorf("JDK 版本 %q 含非法数字段 %q", s, p)
		}
		nums[i] = n
	}
	if nums[0] < 8 {
		return Spec{}, fmt.Errorf("JDK 主版本 %d 过低（Adoptium 仅提供 8 及以上版本）", nums[0])
	}
	return Spec{Major: nums[0], Minor: nums[1], Security: nums[2]}, nil
}

// FeatureReleasesURL 拼接 Adoptium feature_releases 查询地址。
//
//	@param apiBase string Adoptium API v3 根地址，空串回退 DefaultAPIBase。
//	@param major int JDK 主版本号（如 8、17、21）。
//	@return string 完整查询 URL。
func FeatureReleasesURL(apiBase string, major int) string {
	base := strings.TrimRight(apiBase, "/")
	if base == "" {
		base = DefaultAPIBase
	}
	return fmt.Sprintf("%s/assets/feature_releases/%d/ga?image_type=jdk&jvm_impl=hotspot&heap_size=normal&project=jdk&page_size=20", base, major)
}

// ParseReleases 解析 Adoptium feature_releases API 返回的 JSON 数组。
//
//	@param r io.Reader API 响应内容。
//	@return []Release 发布条目列表。
//	@return error JSON 语法错误时的原因。
func ParseReleases(r io.Reader) ([]Release, error) {
	var rls []Release
	if err := json.NewDecoder(r).Decode(&rls); err != nil {
		return nil, fmt.Errorf("解析 Adoptium 发布清单失败（可能上游格式已变更，请升级 pkgmirror）: %w", err)
	}
	return rls, nil
}

// platformAliases 把 --platform 写法统一映射到 Adoptium API 的 os 字段。
var platformAliases = map[string]string{
	"darwin": "mac",
	"macos":  "mac",
	"osx":    "mac",
	"mac":    "mac",
}

// archAliases 把 --arch 写法统一映射到 Adoptium API 的 architecture 字段。
var archAliases = map[string]string{
	"x86_64":  "x64",
	"amd64":   "x64",
	"x64":     "x64",
	"arm64":   "aarch64",
	"aarch64": "aarch64",
}

// DefaultPlatforms 与 DefaultArchs 是未显式指定过滤条件时的主流平台白名单
// （覆盖 linux/mac/windows × x64/aarch64，避免拉下 aix/solaris/ppc64le 等冷门产物）。
var (
	DefaultPlatforms = []string{"linux", "mac", "windows"}
	DefaultArchs     = []string{"x64", "aarch64"}
)

// Select 从同一主版本的 Adoptium 发布列表中选出匹配目标版本、平台与架构的归档。
//
// 仅保留可移植压缩包（.tar.gz 与 .zip），排除安装器与调试符号等附加产物；
// 多个发布命中同一 Spec 时取版本号最大者。
//
//	@param rls []Release Adoptium API 返回的发布列表。
//	@param spec Spec 目标版本规格。
//	@param platforms []string 平台过滤列表；空时使用 DefaultPlatforms。
//	@param archs []string 架构过滤列表；空时使用 DefaultArchs。
//	@return []File 筛选出的下载文件列表，按文件名升序。
//	@return error 未找到匹配版本或所选平台无产物时的错误。
func Select(rls []Release, spec Spec, platforms, archs []string) ([]File, error) {
	osList := normalizeList(platforms, platformAliases, DefaultPlatforms)
	archList := normalizeList(archs, archAliases, DefaultArchs)

	var best *Release
	var bestVer string
	for i := range rls {
		r := &rls[i]
		vd := r.VersionData
		if vd.Major != spec.Major {
			continue
		}
		if spec.Minor >= 0 && vd.Minor != spec.Minor {
			continue
		}
		if spec.Security >= 0 && vd.Security != spec.Security {
			continue
		}
		ver := formatVersionData(vd)
		if best == nil || CompareVersion(ver, bestVer) > 0 {
			best = r
			bestVer = ver
		}
	}
	if best == nil {
		return nil, fmt.Errorf("Adoptium 发布清单中没有匹配 %s 的 GA 发布", spec)
	}

	seen := map[string]bool{}
	var out []File
	for _, b := range best.Binaries {
		if b.ImageType != "" && b.ImageType != "jdk" {
			continue
		}
		if !contains(osList, strings.ToLower(b.OS)) || !contains(archList, strings.ToLower(b.Architecture)) {
			continue
		}
		name := b.Package.Name
		if name == "" || b.Package.Link == "" || !isArchiveFilename(name) {
			continue
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, File{
			Version:  bestVer,
			Filename: name,
			URL:      b.Package.Link,
			SHA256:   strings.ToLower(strings.TrimSpace(b.Package.Checksum)),
			Size:     b.Package.Size,
			OS:       b.OS,
			Arch:     b.Architecture,
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("JDK %s 在所选平台/架构（os=%v arch=%v）下没有可下载压缩包", bestVer, osList, archList)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Filename < out[j].Filename })
	return out, nil
}

// formatVersionData 把 Adoptium VersionData 格式化为简明版本号（如 "21.0.5" 或 "8u432"）。
func formatVersionData(vd VersionData) string {
	if vd.Major == 8 {
		if vd.Security > 0 {
			return fmt.Sprintf("8u%d", vd.Security)
		}
		return "8"
	}
	return fmt.Sprintf("%d.%d.%d", vd.Major, vd.Minor, vd.Security)
}

// isArchiveFilename 判断文件名是否为可移植压缩包（tar.gz / zip）。
func isArchiveFilename(name string) bool {
	low := strings.ToLower(name)
	return strings.HasSuffix(low, ".tar.gz") || strings.HasSuffix(low, ".zip")
}

// normalizeList 把用户筛选参数按别名表统一映射；空输入回退默认值。
func normalizeList(in []string, aliases map[string]string, def []string) []string {
	if len(in) == 0 {
		return def
	}
	out := make([]string, 0, len(in))
	for _, v := range in {
		low := strings.ToLower(strings.TrimSpace(v))
		if low == "" {
			continue
		}
		if c, ok := aliases[low]; ok {
			out = append(out, c)
		} else {
			out = append(out, low)
		}
	}
	if len(out) == 0 {
		return def
	}
	return out
}

func contains(list []string, target string) bool {
	for _, v := range list {
		if v == target {
			return true
		}
	}
	return false
}

// 常见 JDK 归档文件名的版本提取模式（按匹配精度从高到低排列）。
// 覆盖 Temurin、Oracle JDK、Corretto、Zulu、GraalVM、Dragonwell、Liberica 等主流命名。
var versionPatterns = []*regexp.Regexp{
	// Temurin JDK 8: OpenJDK8U-jdk_x64_linux_hotspot_8u432b06.tar.gz
	regexp.MustCompile(`(?i)[_-](8u\d+)(?:b\d+|[._-]|$)`),
	// Oracle JDK 8: jdk-8u431-linux-x64.tar.gz
	regexp.MustCompile(`(?i)jdk[_-]?(8u\d+)(?:[._-]|$)`),
	// Temurin JDK 11+: OpenJDK21U-jdk_x64_linux_hotspot_21.0.5_11.tar.gz
	regexp.MustCompile(`(?i)hotspot_(\d+\.\d+\.\d+)(?:[._+-]|$)`),
	// Zulu: zulu21.38.21-ca-jdk21.0.5-linux_x64.tar.gz / Oracle: jdk-21.0.5_linux-x64_bin.tar.gz
	regexp.MustCompile(`(?i)jdk[_-]?(\d+\.\d+\.\d+)(?:[._+-]|$)`),
	// Corretto / 通用三段版本号（如 amazon-corretto-21.0.5.11.1-linux-x64.tar.gz）
	regexp.MustCompile(`(?i)(?:corretto|openjdk|java|graalvm|liberica|dragonwell)[_-](\d+\.\d+\.\d+)(?:[._+-]|$)`),
	// 仅带主版本或两段版本的命名（如 jdk-17_windows-x64_bin.zip）
	regexp.MustCompile(`(?i)jdk[_-]?(\d+(?:\.\d+)?)(?:[._+-]|$)`),
}

// VersionOf 从任意厂商的 JDK 归档文件名中提取展示版本号。
//
// 识别常见命名（Temurin、Oracle、Corretto、Zulu、GraalVM 等），无法识别
// 时返回空串（浏览页显示 "-"，仍可正常下载与按文件名删除）。
//
//	@param filename string JDK 归档文件名。
//	@return string 提取出的版本号（如 "21.0.5"、"8u432"、"17"）；无法识别为空串。
func VersionOf(filename string) string {
	// 去掉伴随校验后缀后再匹配，确保 filename.sha256 与主文件解析出同一版本
	base := strings.TrimSuffix(filename, ".sha256")
	for _, re := range versionPatterns {
		if m := re.FindStringSubmatch(base); m != nil {
			return m[1]
		}
	}
	return ""
}

// CompareVersion 按数值顺序比较两个 JDK 版本串（如 "21.0.5"、"8u432"、"17"），
// 返回 -1/0/1；空串或无法解析的串排在可解析串之后。
func CompareVersion(a, b string) int {
	va, oka := parseComparableVer(a)
	vb, okb := parseComparableVer(b)
	switch {
	case !oka && !okb:
		return strings.Compare(a, b)
	case !oka:
		return 1
	case !okb:
		return -1
	}
	for i := 0; i < 3; i++ {
		if va[i] != vb[i] {
			if va[i] < vb[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

// parseComparableVer 把 "21.0.5"、"17"、"8u432" 解析为三段整数以便比较。
func parseComparableVer(v string) ([3]int, bool) {
	var out [3]int
	if v == "" {
		return out, false
	}
	if m := spec8uRe.FindStringSubmatch(v); m != nil {
		sec, _ := strconv.Atoi(m[1])
		return [3]int{8, 0, sec}, true
	}
	parts := strings.Split(v, ".")
	if len(parts) > 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// VersionArgMatch 判断归档解析出的版本 ver 是否命中删除参数 arg。
//
// 支持精确匹配（21.0.5 / 8u432），以及前缀匹配：
//   - "21" 匹配 "21" 与 "21.*"
//   - "21.0" 匹配 "21.0" 与 "21.0.*"
//   - "8" 匹配 "8"、"8.*" 与 "8u*"
//
//	@param arg string 删除命令中的版本参数。
//	@param ver string 从文件名提取出的版本号。
//	@return bool 命中时为 true。
func VersionArgMatch(arg, ver string) bool {
	if arg == "" || ver == "" {
		return false
	}
	if arg == ver {
		return true
	}
	if arg == "8" && strings.HasPrefix(ver, "8u") {
		return true
	}
	return strings.Count(arg, ".") <= 1 && strings.HasPrefix(ver, arg+".")
}

// skippedExts 是扫描手工 JDK 目录时跳过的伴随/元数据扩展名。
var skippedExts = []string{
	".sha256", ".sha1", ".md5", ".sha512", ".asc", ".sig", ".txt", ".json", ".xml", ".md",
}

// ScanDir 递归扫描用户手工放置 JDK 安装包的目录，返回全部可收录文件路径。
//
// 支持单目录或按版本分层的多个子目录；自动跳过隐藏文件（"." 开头）与
// 校验/说明伴随文件。由于镜像采用 flat 布局，不同子目录出现同名文件时
// 报错，避免静默覆盖。
//
//	@param dir string 待扫描的本地目录路径。
//	@return []string 排序后的本地文件绝对/相对路径列表。
//	@return error 目录不存在、含非法文件名、同名冲突或无可用文件时的错误。
func ScanDir(dir string) ([]string, error) {
	var files []string
	seenName := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if p != dir && strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(name, ".") {
			return nil
		}
		low := strings.ToLower(name)
		for _, ext := range skippedExts {
			if strings.HasSuffix(low, ext) {
				return nil
			}
		}
		if !fileRe.MatchString(name) {
			return fmt.Errorf("文件名 %q 包含非法字符（仅允许字母、数字与 . _ + -），请重命名后再收录", name)
		}
		if prev, dup := seenName[name]; dup {
			return fmt.Errorf("目录中存在同名文件 %q（%s 与 %s），flat 布局无法共存，请去重后重试", name, prev, p)
		}
		seenName[name] = p
		files = append(files, p)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("目录 %s 下未找到可收录的 JDK 文件", dir)
	}
	sort.Strings(files)
	return files, nil
}
