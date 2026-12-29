package maven

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidationAndCoordSpec(t *testing.T) {
	if !ValidGroupID("org.apache.commons") || ValidGroupID("../etc") || ValidGroupID("org..apache") || ValidGroupID("") {
		t.Error("ValidGroupID 判定异常")
	}
	if !ValidArtifactID("commons-lang3") || ValidArtifactID("a/b") || ValidArtifactID("..") {
		t.Error("ValidArtifactID 判定异常")
	}
	if !ValidVersion("3.14.0") || !ValidVersion("1.0.0-SNAPSHOT") || ValidVersion("1.0/2.0") || ValidVersion("..") {
		t.Error("ValidVersion 判定异常")
	}
	if g, a, ok := ValidCoord("org.apache.commons:commons-lang3"); !ok || g != "org.apache.commons" || a != "commons-lang3" {
		t.Error("ValidCoord 正常输入失败")
	}
	if _, _, ok := ValidCoord("a:b:c"); ok {
		t.Error("ValidCoord 应拒绝三段坐标")
	}

	spec, err := ParseCoordSpec("io.netty:netty-transport-native-epoll:4.1.100.Final:jar:linux-x86_64")
	if err != nil {
		t.Fatalf("ParseCoordSpec 失败: %v", err)
	}
	if spec.GroupID != "io.netty" || spec.Packaging != "jar" || spec.Classifier != "linux-x86_64" {
		t.Errorf("ParseCoordSpec 结果不符: %+v", spec)
	}
	if _, err := ParseCoordSpec("only-one-part"); err == nil {
		t.Error("单段坐标应报错")
	}

	base, algo, ok := SplitChecksumSuffix("demo-1.0.jar.sha1")
	if !ok || base != "demo-1.0.jar" || algo != "sha1" {
		t.Errorf("SplitChecksumSuffix 异常: %q %q %v", base, algo, ok)
	}
	if _, _, ok := SplitChecksumSuffix(".sha1"); ok {
		t.Error("裸校验和后缀不应匹配")
	}
}

func TestCompareVersionAndMetadata(t *testing.T) {
	if CompareVersion("3.14.0", "3.2.1") <= 0 {
		t.Error("3.14.0 应大于 3.2.1")
	}
	if CompareVersion("1.0.0", "1.0.0-SNAPSHOT") <= 0 {
		t.Error("正式版 1.0.0 应大于 1.0.0-SNAPSHOT")
	}
	if CompareVersion("1.0.0-rc1", "1.0.0-alpha1") <= 0 {
		t.Error("rc 应大于 alpha")
	}

	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	xmlBytes := BuildArtifactMetadata("com.example", "demo", []string{"1.2.0-SNAPSHOT", "1.0.0", "1.1.0"}, now)
	m, err := ParseMetadata(strings.NewReader(string(xmlBytes)))
	if err != nil {
		t.Fatalf("ParseMetadata 失败: %v", err)
	}
	if m.Versioning.Latest != "1.2.0-SNAPSHOT" || m.Versioning.Release != "1.1.0" {
		t.Errorf("metadata latest/release 不符: %+v", m.Versioning)
	}
	if got := LatestFromMetadata(m); got != "1.1.0" {
		t.Errorf("LatestFromMetadata 应优先返回 release=1.1.0，实际 %q", got)
	}
	if len(m.Versioning.Versions) != 3 || m.Versioning.Versions[0] != "1.0.0" || m.Versioning.Versions[2] != "1.2.0-SNAPSHOT" {
		t.Errorf("versions 排序不符: %v", m.Versioning.Versions)
	}
}

func TestBuildSnapshotMetadata(t *testing.T) {
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	// 非时间戳 SNAPSHOT：返回 false 让 Maven 回退拉 *-SNAPSHOT.jar
	if _, ok := BuildSnapshotMetadata("com.example", "demo", "1.0.0-SNAPSHOT", []string{"demo-1.0.0-SNAPSHOT.jar", "demo-1.0.0-SNAPSHOT.pom"}, now); ok {
		t.Error("无时间戳文件时不应合成 snapshot metadata")
	}
	// 带时间戳多构建：选最新 buildNumber
	files := []string{
		"demo-1.0.0-20261229.090000-1.jar",
		"demo-1.0.0-20261229.090000-1.pom",
		"demo-1.0.0-20261229.101500-2.jar",
		"demo-1.0.0-20261229.101500-2.pom",
		"demo-1.0.0-20261229.101500-2-sources.jar",
		"demo-1.0.0-20261229.101500-2.jar.sha1",
	}
	data, ok := BuildSnapshotMetadata("com.example", "demo", "1.0.0-SNAPSHOT", files, now)
	if !ok {
		t.Fatal("期望成功合成 snapshot metadata")
	}
	m, err := ParseMetadata(strings.NewReader(string(data)))
	if err != nil {
		t.Fatalf("解析合成的 snapshot metadata 失败: %v", err)
	}
	if m.Versioning.Snapshot == nil || m.Versioning.Snapshot.Timestamp != "20261229.101500" || m.Versioning.Snapshot.BuildNumber != 2 {
		t.Errorf("snapshot 头信息不符: %+v", m.Versioning.Snapshot)
	}
	if len(m.Versioning.SnapshotVersions) != 3 {
		t.Errorf("期望 3 条 snapshotVersion（jar/pom/sources），实际 %d: %+v", len(m.Versioning.SnapshotVersions), m.Versioning.SnapshotVersions)
	}
}

func TestParsePOMAndDepCoords(t *testing.T) {
	raw := `<?xml version="1.0" encoding="ISO-8859-1"?>
<project>
  <parent>
    <groupId>org.springframework.boot</groupId>
    <artifactId>spring-boot-starter-parent</artifactId>
    <version>3.3.0</version>
  </parent>
  <artifactId>my-app</artifactId>
  <properties>
    <guava.group>com.google.guava</guava.group>
    <guava.ver>33.0.0-jre</guava.ver>
  </properties>
  <dependencyManagement>
    <dependencies>
      <dependency>
        <groupId>org.springframework.cloud</groupId>
        <artifactId>spring-cloud-dependencies</artifactId>
        <version>2023.0.1</version>
        <type>pom</type>
        <scope>import</scope>
      </dependency>
    </dependencies>
  </dependencyManagement>
  <dependencies>
    <dependency>
      <groupId>${project.groupId}</groupId>
      <artifactId>sibling-mod</artifactId>
      <version>${project.version}</version>
    </dependency>
    <dependency>
      <groupId>${guava.group}</groupId>
      <artifactId>guava</artifactId>
      <version>${guava.ver}</version>
    </dependency>
    <dependency>
      <groupId>${unknown.prop}</groupId>
      <artifactId>ignored</artifactId>
    </dependency>
  </dependencies>
</project>`
	p, err := ParsePOM(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("ParsePOM 失败: %v", err)
	}
	if p.GroupID != "org.springframework.boot" || p.Version != "3.3.0" || p.Packaging != "jar" {
		t.Errorf("继承与默认 packaging 不符: %+v", p)
	}
	coords := DepCoords(p)
	want := []string{
		"com.google.guava:guava",
		"org.springframework.boot:sibling-mod",
		"org.springframework.boot:spring-boot-starter-parent",
		"org.springframework.cloud:spring-cloud-dependencies",
	}
	if strings.Join(coords, ",") != strings.Join(want, ",") {
		t.Errorf("DepCoords = %v，期望 %v", coords, want)
	}
}

func TestScanLocalRepo(t *testing.T) {
	dir := t.TempDir()
	// 1. 普通 release 构件 + 各种 Maven 本地缓存噪音
	relDir := filepath.Join(dir, "org", "apache", "commons", "commons-lang3", "3.14.0")
	os.MkdirAll(relDir, 0o755)
	os.WriteFile(filepath.Join(relDir, "commons-lang3-3.14.0.jar"), []byte("jar"), 0o644)
	os.WriteFile(filepath.Join(relDir, "commons-lang3-3.14.0.pom"), []byte("<project/>"), 0o644)
	os.WriteFile(filepath.Join(relDir, "commons-lang3-3.14.0.jar.sha1"), []byte("abc"), 0o644)
	os.WriteFile(filepath.Join(relDir, "_remote.repositories"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(relDir, "commons-lang3-3.14.0.jar.lastUpdated"), []byte("x"), 0o644)
	// artifact 级 metadata 应跳过
	os.WriteFile(filepath.Join(dir, "org", "apache", "commons", "commons-lang3", "maven-metadata-central.xml"), []byte("<metadata/>"), 0o644)

	// 2. SNAPSHOT 构件 + 远程缓存的 maven-metadata-central.xml（带时间戳，应归一为 maven-metadata.xml）
	snapDir := filepath.Join(dir, "com", "example", "demo", "1.0.0-SNAPSHOT")
	os.MkdirAll(snapDir, 0o755)
	os.WriteFile(filepath.Join(snapDir, "demo-1.0.0-20261229.101500-2.jar"), []byte("sjar"), 0o644)
	os.WriteFile(filepath.Join(snapDir, "demo-1.0.0-20261229.101500-2.pom"), []byte("<project/>"), 0o644)
	os.WriteFile(filepath.Join(snapDir, "maven-metadata-central.xml"), []byte(`<metadata><groupId>com.example</groupId><artifactId>demo</artifactId><version>1.0.0-SNAPSHOT</version><versioning><snapshot><timestamp>20261229.101500</timestamp><buildNumber>2</buildNumber></snapshot></versioning></metadata>`), 0o644)
	os.WriteFile(filepath.Join(snapDir, "maven-metadata-local.xml"), []byte(`<metadata><versioning><snapshot><localCopy>true</localCopy></snapshot></versioning></metadata>`), 0o644)

	got, err := ScanLocalRepo(dir)
	if err != nil {
		t.Fatalf("ScanLocalRepo 失败: %v", err)
	}
	var paths []string
	for _, f := range got {
		paths = append(paths, f.RelPath())
	}
	want := []string{
		"com/example/demo/1.0.0-SNAPSHOT/demo-1.0.0-20261229.101500-2.jar",
		"com/example/demo/1.0.0-SNAPSHOT/demo-1.0.0-20261229.101500-2.pom",
		"com/example/demo/1.0.0-SNAPSHOT/maven-metadata.xml",
		"org/apache/commons/commons-lang3/3.14.0/commons-lang3-3.14.0.jar",
		"org/apache/commons/commons-lang3/3.14.0/commons-lang3-3.14.0.pom",
	}
	if strings.Join(paths, "\n") != strings.Join(want, "\n") {
		t.Fatalf("ScanLocalRepo 结果不符:\n实际:\n%s\n期望:\n%s", strings.Join(paths, "\n"), strings.Join(want, "\n"))
	}
}
