// Package maven 实现 Maven 2 仓库协议相关的纯函数与解析：GAV 坐标与路径
// 白名单校验、版本比较、maven-metadata.xml 解析与合成（含 -SNAPSHOT 时间戳
// 元数据）、POM 依赖与 BOM 提取、以及本地 Maven 2 仓库目录扫描。
// 服务端（/mirror/maven/ 与级联删除）与下载客户端（download maven）共用本包。
package maven

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DefaultRepoURL 是客户端未配置上游仓库时的默认 Maven Central 地址。
const DefaultRepoURL = "https://repo.maven.apache.org/maven2"

// ChecksumAlgos 是服务端按需支持的校验和扩展名到算法名的映射。
var ChecksumAlgos = map[string]string{
	".sha1":   "sha1",
	".md5":    "md5",
	".sha256": "sha256",
	".sha512": "sha512",
}

// SplitChecksumSuffix 判断文件名是否以受支持的校验和扩展名结尾。
//
//	@param filename string 文件名（如 "foo-1.0.jar.sha1"）。
//	@return string 去掉校验和后缀后的主文件名（如 "foo-1.0.jar"）。
//	@return string 算法名（sha1 / md5 / sha256 / sha512）。
//	@return bool 命中受支持校验和后缀且主文件名非空时为 true。
func SplitChecksumSuffix(filename string) (base, algo string, ok bool) {
	for ext, name := range ChecksumAlgos {
		if strings.HasSuffix(filename, ext) && len(filename) > len(ext) {
			return strings.TrimSuffix(filename, ext), name, true
		}
	}
	return "", "", false
}

// IsCacheOrTemp 报告文件名是否为服务端生成的校验和缓存或临时文件
// （目录扫描统计、浏览页列表与版本目录判定时均跳过这些文件）。
//
//	@param filename string 文件名。
//	@return bool 为缓存或临时文件时为 true。
func IsCacheOrTemp(filename string) bool {
	if strings.HasPrefix(filename, ".part-") {
		return true
	}
	_, _, ok := SplitChecksumSuffix(filename)
	return ok
}

var (
	groupSegRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]*$`)
	artifactRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)
	versionRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)
	fileRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)
)

// ValidGroupID 校验 Maven groupId（点分隔的合法段，拒绝空段与路径穿越）。
//
//	@param g string groupId（如 "org.apache.commons"）。
//	@return bool 合法时为 true。
func ValidGroupID(g string) bool {
	if g == "" || len(g) > 256 {
		return false
	}
	for _, seg := range strings.Split(g, ".") {
		if !groupSegRe.MatchString(seg) {
			return false
		}
	}
	return true
}

// ValidArtifactID 校验 Maven artifactId（拒绝路径分隔符与 ".."）。
//
//	@param a string artifactId（如 "commons-lang3"）。
//	@return bool 合法时为 true。
func ValidArtifactID(a string) bool {
	return len(a) > 0 && len(a) <= 256 && !strings.Contains(a, "..") && artifactRe.MatchString(a)
}

// ValidVersion 校验 Maven 版本号（如 "3.14.0"、"1.0.0-SNAPSHOT"、"2.17.2.Final"）。
//
//	@param v string 版本号。
//	@return bool 合法时为 true。
func ValidVersion(v string) bool {
	return len(v) > 0 && len(v) <= 128 && !strings.Contains(v, "..") && versionRe.MatchString(v)
}

// ValidFilename 校验 Maven 构件文件名。
//
//	@param name string 文件名。
//	@return bool 合法时为 true。
func ValidFilename(name string) bool {
	return len(name) > 0 && len(name) <= 256 && !strings.Contains(name, "..") && fileRe.MatchString(name)
}

// ValidCoord 校验并拆分 "groupId:artifactId" 坐标。
//
//	@param coord string 坐标串（如 "org.apache.commons:commons-lang3"）。
//	@return string groupId。
//	@return string artifactId。
//	@return bool 坐标合法时为 true。
func ValidCoord(coord string) (groupID, artifactID string, ok bool) {
	g, a, found := strings.Cut(coord, ":")
	if !found || strings.Contains(a, ":") {
		return "", "", false
	}
	if !ValidGroupID(g) || !ValidArtifactID(a) {
		return "", "", false
	}
	return g, a, true
}

// GroupToPath 把 groupId 转为仓库斜杠路径（"org.apache.commons" → "org/apache/commons"）。
//
//	@param groupID string 合法的 groupId。
//	@return string 斜杠分隔路径。
func GroupToPath(groupID string) string {
	return strings.ReplaceAll(groupID, ".", "/")
}

// IsSnapshot 报告版本号是否为 Maven -SNAPSHOT 版本。
//
//	@param version string 版本号。
//	@return bool 以 "-SNAPSHOT" 结尾时为 true。
func IsSnapshot(version string) bool {
	return strings.HasSuffix(version, "-SNAPSHOT")
}

// CoordSpec 是命令行传入的 Maven 坐标规格：
// groupId:artifactId[:version[:packaging[:classifier]]]。
type CoordSpec struct {
	GroupID    string
	ArtifactID string
	Version    string // 空表示查上游 maven-metadata.xml 取最新版
	Packaging  string // 空表示按 POM 的 <packaging>（默认 jar）
	Classifier string // 可选，如 linux-x86_64、sources
}

// Coord 返回 "groupId:artifactId"。
func (c CoordSpec) Coord() string {
	return c.GroupID + ":" + c.ArtifactID
}

// String 返回便于日志展示的坐标串。
func (c CoordSpec) String() string {
	s := c.GroupID + ":" + c.ArtifactID
	if c.Version != "" {
		s += ":" + c.Version
	}
	if c.Packaging != "" {
		s += ":" + c.Packaging
	}
	if c.Classifier != "" {
		s += ":" + c.Classifier
	}
	return s
}

// ParseCoordSpec 解析命令行坐标（支持 2~5 段冒号分隔格式）。
//
//	@param raw string 坐标串（如 "org.apache.commons:commons-lang3:3.14.0"）。
//	@return CoordSpec 解析结果。
//	@return error 段数非法或字段不合规时的错误。
func ParseCoordSpec(raw string) (CoordSpec, error) {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) < 2 || len(parts) > 5 {
		return CoordSpec{}, fmt.Errorf("Maven 坐标 %q 格式非法（应为 groupId:artifactId[:version[:packaging[:classifier]]]）", raw)
	}
	c := CoordSpec{GroupID: parts[0], ArtifactID: parts[1]}
	if !ValidGroupID(c.GroupID) {
		return CoordSpec{}, fmt.Errorf("Maven 坐标 %q 的 groupId 非法", raw)
	}
	if !ValidArtifactID(c.ArtifactID) {
		return CoordSpec{}, fmt.Errorf("Maven 坐标 %q 的 artifactId 非法", raw)
	}
	if len(parts) >= 3 && parts[2] != "" {
		if !ValidVersion(parts[2]) {
			return CoordSpec{}, fmt.Errorf("Maven 坐标 %q 的 version 非法", raw)
		}
		c.Version = parts[2]
	}
	if len(parts) >= 4 && parts[3] != "" {
		if !ValidArtifactID(parts[3]) {
			return CoordSpec{}, fmt.Errorf("Maven 坐标 %q 的 packaging 非法", raw)
		}
		c.Packaging = parts[3]
	}
	if len(parts) == 5 && parts[4] != "" {
		if !ValidArtifactID(parts[4]) {
			return CoordSpec{}, fmt.Errorf("Maven 坐标 %q 的 classifier 非法", raw)
		}
		c.Classifier = parts[4]
	}
	return c, nil
}

// qualifierOrder 是 Maven ComparableVersion 中常见限定词的先后权重，
// 正式版（空限定词）权重为 0，预发布为负，服务包（sp）为正。
var qualifierOrder = map[string]int{
	"alpha":     -5,
	"a":         -5,
	"beta":      -4,
	"b":         -4,
	"milestone": -3,
	"m":         -3,
	"rc":        -2,
	"cr":        -2,
	"snapshot":  -1,
	"":          0,
	"ga":        0,
	"final":     0,
	"release":   0,
	"sp":        1,
}

type verToken struct {
	isNum bool
	num   int
	str   string
}

func tokenizeVersion(v string) []verToken {
	parts := strings.FieldsFunc(v, func(r rune) bool { return r == '.' || r == '-' || r == '_' })
	out := make([]verToken, 0, len(parts))
	for _, p := range parts {
		if n, err := strconv.Atoi(p); err == nil && n >= 0 {
			out = append(out, verToken{isNum: true, num: n})
		} else {
			out = append(out, verToken{str: strings.ToLower(p)})
		}
	}
	return out
}

// CompareVersion 按 Maven ComparableVersion 近似规则比较两个版本号，返回 -1/0/1。
//
// 数字段按数值比较且优先于限定词；常见预发布限定词（alpha < beta < milestone <
// rc < snapshot < 正式版/final/ga < sp）按语义权重排序，供 maven-metadata.xml
// 与浏览页版本排序使用。
//
//	@param a string 版本号 A。
//	@param b string 版本号 B。
//	@return int a < b 返回 -1，相等返回 0，a > b 返回 1。
func CompareVersion(a, b string) int {
	if a == b {
		return 0
	}
	ta, tb := tokenizeVersion(a), tokenizeVersion(b)
	n := len(ta)
	if len(tb) > n {
		n = len(tb)
	}
	for i := 0; i < n; i++ {
		if i >= len(ta) {
			// a 较短：若 b 多出的是预发布限定词（如 1.0 vs 1.0-SNAPSHOT），a 更大
			if !tb[i].isNum {
				if rank, ok := qualifierOrder[tb[i].str]; ok && rank < 0 {
					return 1
				}
			}
			return -1
		}
		if i >= len(tb) {
			if !ta[i].isNum {
				if rank, ok := qualifierOrder[ta[i].str]; ok && rank < 0 {
					return -1
				}
			}
			return 1
		}
		x, y := ta[i], tb[i]
		switch {
		case x.isNum && y.isNum:
			if x.num != y.num {
				if x.num < y.num {
					return -1
				}
				return 1
			}
		case x.isNum != y.isNum:
			if x.isNum {
				return 1
			}
			return -1
		default:
			if x.str == y.str {
				continue
			}
			rx, okx := qualifierOrder[x.str]
			ry, oky := qualifierOrder[y.str]
			if okx && oky && rx != ry {
				if rx < ry {
					return -1
				}
				return 1
			}
			if x.str < y.str {
				return -1
			}
			return 1
		}
	}
	return strings.Compare(a, b)
}

// Metadata 对应 Maven 仓库的 maven-metadata.xml 结构（同时覆盖 artifact 级与
// -SNAPSHOT 版本级元数据）。
type Metadata struct {
	XMLName    xml.Name   `xml:"metadata"`
	GroupID    string     `xml:"groupId"`
	ArtifactID string     `xml:"artifactId"`
	Version    string     `xml:"version,omitempty"`
	Versioning Versioning `xml:"versioning"`
}

// Versioning 是 maven-metadata.xml 中的 <versioning> 节点。
type Versioning struct {
	Latest           string            `xml:"latest,omitempty"`
	Release          string            `xml:"release,omitempty"`
	Snapshot         *SnapshotMeta     `xml:"snapshot,omitempty"`
	Versions         []string          `xml:"versions>version,omitempty"`
	SnapshotVersions []SnapshotVersion `xml:"snapshotVersions>snapshotVersion,omitempty"`
	LastUpdated      string            `xml:"lastUpdated,omitempty"`
}

// SnapshotMeta 是 -SNAPSHOT 版本级元数据中的最新时间戳构建信息。
type SnapshotMeta struct {
	Timestamp   string `xml:"timestamp,omitempty"`
	BuildNumber int    `xml:"buildNumber,omitempty"`
	LocalCopy   bool   `xml:"localCopy,omitempty"`
}

// SnapshotVersion 描述 -SNAPSHOT 中某个具体扩展名/classifier 的最新时间戳值。
type SnapshotVersion struct {
	Classifier string `xml:"classifier,omitempty"`
	Extension  string `xml:"extension"`
	Value      string `xml:"value"`
	Updated    string `xml:"updated"`
}

// newXMLDecoder 构造宽松字符集的 XML 解码器。
// 部分老旧 POM / metadata 声明 ISO-8859-1 等编码，Go 标准库默认会因
// CharsetReader 为空直接报错，此处直接返回原输入流以兼容老构件。
func newXMLDecoder(r io.Reader) *xml.Decoder {
	dec := xml.NewDecoder(r)
	dec.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) {
		return input, nil
	}
	return dec
}

// ParseMetadata 解析 maven-metadata.xml。
//
//	@param r io.Reader XML 内容。
//	@return Metadata 解析结果。
//	@return error XML 语法错误时的原因。
func ParseMetadata(r io.Reader) (Metadata, error) {
	var m Metadata
	if err := newXMLDecoder(r).Decode(&m); err != nil {
		return Metadata{}, fmt.Errorf("解析 maven-metadata.xml 失败: %w", err)
	}
	return m, nil
}

// LatestFromMetadata 从上游 artifact 级 maven-metadata.xml 选取要下载的版本。
//
// 优先返回 <release>（稳定版），其次 <latest>，两者均空时从 <versions> 中
// 选最大非 SNAPSHOT 版本（全为 SNAPSHOT 时取最大版本）。
//
//	@param m Metadata 已解析的元数据。
//	@return string 选出的版本号；元数据无版本信息时为空串。
func LatestFromMetadata(m Metadata) string {
	if v := strings.TrimSpace(m.Versioning.Release); v != "" {
		return v
	}
	if v := strings.TrimSpace(m.Versioning.Latest); v != "" {
		return v
	}
	var bestRelease, bestAny string
	for _, raw := range m.Versioning.Versions {
		v := strings.TrimSpace(raw)
		if v == "" {
			continue
		}
		if bestAny == "" || CompareVersion(v, bestAny) > 0 {
			bestAny = v
		}
		if !IsSnapshot(v) && (bestRelease == "" || CompareVersion(v, bestRelease) > 0) {
			bestRelease = v
		}
	}
	if bestRelease != "" {
		return bestRelease
	}
	return bestAny
}

// BuildArtifactMetadata 按镜像内已存在的版本列表合成 artifact 级 maven-metadata.xml。
//
// versions 按 Maven 版本序升序输出；<latest> 取最大版本，<release> 取最大
// 非 SNAPSHOT 版本（全为 SNAPSHOT 时省略 <release>）。
//
//	@param groupID string groupId。
//	@param artifactID string artifactId。
//	@param versions []string 已镜像的版本列表。
//	@param updated time.Time 元数据更新时间（写为 UTC yyyyMMddHHmmss）。
//	@return []byte 完整 XML 字节（含 XML 声明）。
func BuildArtifactMetadata(groupID, artifactID string, versions []string, updated time.Time) []byte {
	sorted := append([]string(nil), versions...)
	sort.Slice(sorted, func(i, j int) bool { return CompareVersion(sorted[i], sorted[j]) < 0 })
	latest := ""
	release := ""
	for _, v := range sorted {
		latest = v
		if !IsSnapshot(v) {
			release = v
		}
	}
	m := Metadata{
		GroupID:    groupID,
		ArtifactID: artifactID,
		Versioning: Versioning{
			Latest:      latest,
			Release:     release,
			Versions:    sorted,
			LastUpdated: updated.UTC().Format("20060102150405"),
		},
	}
	return marshalXML(m)
}

// snapshotFileRe 匹配时间戳 SNAPSHOT 构件文件名后缀部分：
// "{timestamp}-{buildNumber}[-{classifier}].{ext}"。
var snapshotFileRe = regexp.MustCompile(`^(\d{8}\.\d{6})-(\d+)(?:-([A-Za-z0-9._-]+))?\.([A-Za-z0-9]+)$`)

// BuildSnapshotMetadata 从 -SNAPSHOT 版本目录的文件名列表合成版本级 maven-metadata.xml。
//
// 仅当目录中存在时间戳构建文件（如 foo-1.0.0-20261229.101500-3.jar）时返回
// ok=true；若目录中只有非时间戳文件（如 foo-1.0.0-SNAPSHOT.jar），返回
// ok=false，服务端据此返回 404 让 Maven 自动回退直接下载 *-SNAPSHOT.* 文件。
//
//	@param groupID string groupId。
//	@param artifactID string artifactId。
//	@param version string 以 -SNAPSHOT 结尾的版本号。
//	@param filenames []string 该版本目录下的全部文件名。
//	@param updated time.Time 更新时间。
//	@return []byte 合成的 XML；无时间戳文件时为 nil。
//	@return bool 存在时间戳构建时为 true。
func BuildSnapshotMetadata(groupID, artifactID, version string, filenames []string, updated time.Time) ([]byte, bool) {
	if !IsSnapshot(version) {
		return nil, false
	}
	baseVer := strings.TrimSuffix(version, "-SNAPSHOT")
	prefix := artifactID + "-" + baseVer + "-"

	type snapItem struct {
		ts         string
		build      int
		classifier string
		ext        string
		value      string
	}
	var items []snapItem
	bestTS := ""
	bestBuild := -1
	for _, name := range filenames {
		if IsCacheOrTemp(name) || name == "maven-metadata.xml" || !strings.HasPrefix(name, prefix) {
			continue
		}
		rest := strings.TrimPrefix(name, prefix)
		m := snapshotFileRe.FindStringSubmatch(rest)
		if m == nil {
			continue
		}
		ts := m[1]
		build, _ := strconv.Atoi(m[2])
		cls := m[3]
		ext := m[4]
		if ts > bestTS || (ts == bestTS && build > bestBuild) {
			bestTS = ts
			bestBuild = build
		}
		items = append(items, snapItem{
			ts:         ts,
			build:      build,
			classifier: cls,
			ext:        ext,
			value:      fmt.Sprintf("%s-%s-%d", baseVer, ts, build),
		})
	}
	if len(items) == 0 {
		return nil, false
	}

	// 每个 (classifier, ext) 仅保留最新一次时间戳构建
	type key struct{ cls, ext string }
	latestByKey := map[key]snapItem{}
	for _, it := range items {
		k := key{it.classifier, it.ext}
		prev, ok := latestByKey[k]
		if !ok || it.ts > prev.ts || (it.ts == prev.ts && it.build > prev.build) {
			latestByKey[k] = it
		}
	}
	tsCompact := strings.ReplaceAll(bestTS, ".", "")
	var snapVers []SnapshotVersion
	for _, it := range latestByKey {
		snapVers = append(snapVers, SnapshotVersion{
			Classifier: it.classifier,
			Extension:  it.ext,
			Value:      it.value,
			Updated:    strings.ReplaceAll(it.ts, ".", ""),
		})
	}
	sort.Slice(snapVers, func(i, j int) bool {
		if snapVers[i].Classifier != snapVers[j].Classifier {
			return snapVers[i].Classifier < snapVers[j].Classifier
		}
		return snapVers[i].Extension < snapVers[j].Extension
	})
	m := Metadata{
		GroupID:    groupID,
		ArtifactID: artifactID,
		Version:    version,
		Versioning: Versioning{
			Snapshot: &SnapshotMeta{
				Timestamp:   bestTS,
				BuildNumber: bestBuild,
			},
			SnapshotVersions: snapVers,
			LastUpdated:      firstNonEmpty(tsCompact, updated.UTC().Format("20060102150405")),
		},
	}
	return marshalXML(m), true
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func marshalXML(v any) []byte {
	body, err := xml.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil
	}
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	buf.Write(body)
	buf.WriteByte('\n')
	return buf.Bytes()
}

// GAV 表示一个 Maven 构件的三段坐标。
type GAV struct {
	GroupID    string
	ArtifactID string
	Version    string
}

// Dependency 是 POM <dependencies> 中的单条依赖声明。
type Dependency struct {
	GroupID    string
	ArtifactID string
	Version    string
	Scope      string
	Type       string
	Classifier string
}

// POM 是从 .pom 文件解析出的关键元数据子集（供直拉选 packaging、依赖闭包
// 追溯 parent/BOM、以及服务端级联删除建图共用）。
type POM struct {
	GroupID      string
	ArtifactID   string
	Version      string
	Packaging    string
	Parent       *GAV
	Properties   map[string]string
	Dependencies []Dependency
	ImportedBOMs []GAV
}

// propMap 用于解析 POM 中 <properties> 下任意标签名键值对。
type propMap map[string]string

func (p *propMap) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	m := map[string]string{}
	for {
		tok, err := d.Token()
		if err != nil {
			if err == io.EOF {
				break
			}
			return err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			var val string
			if err := d.DecodeElement(&val, &t); err != nil {
				return err
			}
			m[t.Name.Local] = strings.TrimSpace(val)
		case xml.EndElement:
			if t.Name == start.Name {
				*p = m
				return nil
			}
		}
	}
	*p = m
	return nil
}

type rawPOM struct {
	GroupID    string `xml:"groupId"`
	ArtifactID string `xml:"artifactId"`
	Version    string `xml:"version"`
	Packaging  string `xml:"packaging"`
	Parent     *struct {
		GroupID    string `xml:"groupId"`
		ArtifactID string `xml:"artifactId"`
		Version    string `xml:"version"`
	} `xml:"parent"`
	Properties   propMap `xml:"properties"`
	Dependencies []struct {
		GroupID    string `xml:"groupId"`
		ArtifactID string `xml:"artifactId"`
		Version    string `xml:"version"`
		Scope      string `xml:"scope"`
		Type       string `xml:"type"`
		Classifier string `xml:"classifier"`
	} `xml:"dependencies>dependency"`
	DepMgmt []struct {
		GroupID    string `xml:"groupId"`
		ArtifactID string `xml:"artifactId"`
		Version    string `xml:"version"`
		Scope      string `xml:"scope"`
		Type       string `xml:"type"`
	} `xml:"dependencyManagement>dependencies>dependency"`
}

// ParsePOM 解析 .pom 文件并做基础属性展开（project.groupId/version、parent 与
// <properties> 自定义属性）。
//
//	@param r io.Reader POM XML 内容。
//	@return POM 解析结果（Packaging 缺省时默认设为 "jar"）。
//	@return error XML 解析失败时的原因。
func ParsePOM(r io.Reader) (POM, error) {
	var raw rawPOM
	if err := newXMLDecoder(r).Decode(&raw); err != nil {
		return POM{}, fmt.Errorf("解析 POM 失败: %w", err)
	}
	p := POM{
		GroupID:    strings.TrimSpace(raw.GroupID),
		ArtifactID: strings.TrimSpace(raw.ArtifactID),
		Version:    strings.TrimSpace(raw.Version),
		Packaging:  strings.TrimSpace(raw.Packaging),
		Properties: map[string]string(raw.Properties),
	}
	if p.Properties == nil {
		p.Properties = map[string]string{}
	}
	if raw.Parent != nil {
		pg := strings.TrimSpace(raw.Parent.GroupID)
		pa := strings.TrimSpace(raw.Parent.ArtifactID)
		pv := strings.TrimSpace(raw.Parent.Version)
		if pg != "" && pa != "" {
			p.Parent = &GAV{GroupID: pg, ArtifactID: pa, Version: pv}
			if p.GroupID == "" {
				p.GroupID = pg
			}
			if p.Version == "" {
				p.Version = pv
			}
		}
	}
	if p.Packaging == "" {
		p.Packaging = "jar"
	}

	resolve := func(s string) string {
		s = strings.TrimSpace(s)
		// 最多展开 3 轮，覆盖属性引用另一属性的常见写法且防止自引用死循环
		for round := 0; round < 3 && strings.Contains(s, "${"); round++ {
			changed := false
			for {
				start := strings.Index(s, "${")
				if start < 0 {
					break
				}
				end := strings.Index(s[start+2:], "}")
				if end < 0 {
					break
				}
				key := s[start+2 : start+2+end]
				val, ok := lookupProp(p, key)
				if !ok {
					break
				}
				s = s[:start] + val + s[start+2+end+1:]
				changed = true
			}
			if !changed {
				break
			}
		}
		return s
	}

	for _, d := range raw.Dependencies {
		p.Dependencies = append(p.Dependencies, Dependency{
			GroupID:    resolve(d.GroupID),
			ArtifactID: resolve(d.ArtifactID),
			Version:    resolve(d.Version),
			Scope:      strings.TrimSpace(d.Scope),
			Type:       strings.TrimSpace(d.Type),
			Classifier: strings.TrimSpace(d.Classifier),
		})
	}
	for _, d := range raw.DepMgmt {
		if strings.EqualFold(strings.TrimSpace(d.Scope), "import") &&
			(strings.TrimSpace(d.Type) == "" || strings.EqualFold(strings.TrimSpace(d.Type), "pom")) {
			p.ImportedBOMs = append(p.ImportedBOMs, GAV{
				GroupID:    resolve(d.GroupID),
				ArtifactID: resolve(d.ArtifactID),
				Version:    resolve(d.Version),
			})
		}
	}
	return p, nil
}

func lookupProp(p POM, key string) (string, bool) {
	switch key {
	case "project.groupId", "pom.groupId":
		return p.GroupID, p.GroupID != ""
	case "project.artifactId", "pom.artifactId":
		return p.ArtifactID, p.ArtifactID != ""
	case "project.version", "pom.version":
		return p.Version, p.Version != ""
	case "project.parent.groupId", "parent.groupId":
		if p.Parent != nil && p.Parent.GroupID != "" {
			return p.Parent.GroupID, true
		}
		return "", false
	case "project.parent.version", "parent.version":
		if p.Parent != nil && p.Parent.Version != "" {
			return p.Parent.Version, true
		}
		return "", false
	}
	v, ok := p.Properties[key]
	return v, ok
}

// DepCoords 提取 POM 引用的全部合法 "groupId:artifactId" 坐标（含 parent、
// dependencies 与 dependencyManagement 的 import BOM），供服务端级联删除建图。
//
// 不区分 scope / optional，全收为保守超集（宁可少删不可多删）；未展开的
// "${...}" 变量因不满足白名单会被自动忽略。
//
//	@param p POM 已解析的 POM。
//	@return []string 排序去重后的坐标列表。
func DepCoords(p POM) []string {
	seen := map[string]bool{}
	var out []string
	add := func(g, a string) {
		if !ValidGroupID(g) || !ValidArtifactID(a) {
			return
		}
		coord := g + ":" + a
		if !seen[coord] {
			seen[coord] = true
			out = append(out, coord)
		}
	}
	if p.Parent != nil {
		add(p.Parent.GroupID, p.Parent.ArtifactID)
	}
	for _, d := range p.Dependencies {
		add(d.GroupID, d.ArtifactID)
	}
	for _, b := range p.ImportedBOMs {
		add(b.GroupID, b.ArtifactID)
	}
	sort.Strings(out)
	return out
}

// PackagingExt 把 POM 的 <packaging> 映射为实际主构件扩展名；返回空串表示
// 该构件本身无独立二进制文件（仅 .pom，如 pom/bom）。
//
//	@param packaging string POM 中的 packaging 字段。
//	@return string 文件扩展名（不含点，如 "jar"、"war"）；无主构件时为空串。
func PackagingExt(packaging string) string {
	switch strings.ToLower(strings.TrimSpace(packaging)) {
	case "pom":
		return ""
	case "", "jar", "bundle", "maven-plugin", "ejb", "eclipse-plugin", "maven-archetype", "hk2-jar":
		return "jar"
	default:
		return strings.ToLower(strings.TrimSpace(packaging))
	}
}

// RepoFile 是扫描本地 Maven 2 仓库目录得到的单个可搬运构件文件。
type RepoFile struct {
	GroupID    string // 如 "org.apache.commons"
	ArtifactID string // 如 "commons-lang3"
	Version    string // 如 "3.14.0" 或 "1.0.0-SNAPSHOT"
	Filename   string // 落盘文件名（SNAPSHOT 下的 maven-metadata-*.xml 会归一为 maven-metadata.xml）
	SourcePath string // 本地源文件完整路径
}

// Coord 返回 "groupId:artifactId"。
func (f RepoFile) Coord() string {
	return f.GroupID + ":" + f.ArtifactID
}

// RelPath 返回在下载产出目录 maven/ 下的相对路径（斜杠分隔）。
func (f RepoFile) RelPath() string {
	return fmt.Sprintf("%s/%s/%s/%s", GroupToPath(f.GroupID), f.ArtifactID, f.Version, f.Filename)
}

// ScanLocalRepo 递归扫描标准 Maven 2 本地仓库目录，提取全部可镜像的真实构件。
//
// 自动跳过 Maven 本地缓存噪音（_remote.repositories、*.lastUpdated、
// resolver-status.properties）、校验/签名文件（*.sha1/*.md5/*.sha256/*.sha512/*.asc）
// 与 artifact/group 级 maven-metadata*.xml（服务端动态合成）；对 -SNAPSHOT
// 版本目录下的远程元数据（maven-metadata-<repo>.xml），若含 <snapshot> 时间戳
// 信息则自动归一为 maven-metadata.xml 一并收录。
//
//	@param repoDir string 本地 Maven 2 仓库根目录。
//	@return []RepoFile 排序去重后的文件列表。
//	@return error 目录读取失败时的原因。
func ScanLocalRepo(repoDir string) ([]RepoFile, error) {
	info, err := os.Stat(repoDir)
	if err != nil {
		return nil, fmt.Errorf("读取本地仓库目录失败: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s 不是目录", repoDir)
	}

	var files []RepoFile
	// 按版本目录分组记录 -SNAPSHOT 候选元数据（优先原生 maven-metadata.xml，
	// 其次带 <snapshot> 时间戳的 maven-metadata-<repoId>.xml）
	type snapMetaCand struct {
		groupID    string
		artifactID string
		version    string
		exact      string   // 目录中直接存在的 maven-metadata.xml 路径
		remotes    []string // 目录中 maven-metadata-*.xml 路径
	}
	snapMetas := map[string]*snapMetaCand{}

	err = filepath.WalkDir(repoDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if p != repoDir && strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if isLocalRepoNoise(name) {
			return nil
		}
		rel, err := filepath.Rel(repoDir, p)
		if err != nil {
			return nil
		}
		segs := strings.Split(filepath.ToSlash(rel), "/")
		// 合法构件至少 4 段：{g1}/.../{artifactId}/{version}/{filename}
		if len(segs) < 4 {
			return nil
		}
		filename := segs[len(segs)-1]
		version := segs[len(segs)-2]
		artifactID := segs[len(segs)-3]
		groupID := strings.Join(segs[:len(segs)-3], ".")
		if !ValidGroupID(groupID) || !ValidArtifactID(artifactID) || !ValidVersion(version) || !ValidFilename(filename) {
			return nil
		}

		// maven-metadata*.xml 特殊处理：非 SNAPSHOT 级全跳过（由服务端动态合成）；
		// SNAPSHOT 版本级延迟决策并归一为 maven-metadata.xml
		if isMetadataFilename(filename) {
			if IsSnapshot(version) {
				key := groupID + ":" + artifactID + ":" + version
				cand, ok := snapMetas[key]
				if !ok {
					cand = &snapMetaCand{groupID: groupID, artifactID: artifactID, version: version}
					snapMetas[key] = cand
				}
				if filename == "maven-metadata.xml" {
					cand.exact = p
				} else {
					cand.remotes = append(cand.remotes, p)
				}
			}
			return nil
		}

		files = append(files, RepoFile{
			GroupID:    groupID,
			ArtifactID: artifactID,
			Version:    version,
			Filename:   filename,
			SourcePath: p,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}

	// 收录 -SNAPSHOT 版本级元数据（优先精确 maven-metadata.xml，否则挑含时间戳的远程缓存文件）
	for _, cand := range snapMetas {
		src := cand.exact
		if src == "" {
			sort.Strings(cand.remotes)
			for _, rp := range cand.remotes {
				if hasSnapshotTimestamp(rp) {
					src = rp
					break
				}
			}
		}
		if src != "" {
			files = append(files, RepoFile{
				GroupID:    cand.groupID,
				ArtifactID: cand.artifactID,
				Version:    cand.version,
				Filename:   "maven-metadata.xml",
				SourcePath: src,
			})
		}
	}

	sort.Slice(files, func(i, j int) bool { return files[i].RelPath() < files[j].RelPath() })
	return files, nil
}

func isLocalRepoNoise(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	if name == "_remote.repositories" || name == "resolver-status.properties" {
		return true
	}
	if IsCacheOrTemp(name) {
		return true
	}
	low := strings.ToLower(name)
	for _, ext := range []string{".lastupdated", ".repositories", ".asc", ".sig", ".lock"} {
		if strings.HasSuffix(low, ext) {
			return true
		}
	}
	return false
}

func isMetadataFilename(name string) bool {
	return name == "maven-metadata.xml" || (strings.HasPrefix(name, "maven-metadata-") && strings.HasSuffix(name, ".xml"))
}

// hasSnapshotTimestamp 检查本地缓存的 maven-metadata-*.xml 是否包含远程时间戳构建信息
// （排除 maven-metadata-local.xml 的 localCopy=true，避免干扰非时间戳回退）。
func hasSnapshotTimestamp(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	m, err := ParseMetadata(f)
	if err != nil {
		return false
	}
	return m.Versioning.Snapshot != nil && m.Versioning.Snapshot.Timestamp != "" && m.Versioning.Snapshot.BuildNumber > 0
}
