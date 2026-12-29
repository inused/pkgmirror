package server

import (
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func uploadMultipart(t *testing.T, handler http.Handler, typ, name, tag, filename string, content []byte) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField("type", typ)
	if name != "" {
		mw.WriteField("name", name)
	}
	if tag != "" {
		mw.WriteField("tag", tag)
	}
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	fw.Write(content)
	mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/upload", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestJDKUploadDownloadBrowseAndDelete(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "jdk"), 0o755)
	s := New(Config{Root: root})
	h := s.Handler()

	// 上传两个同版本不同平台归档 + 一个无法识别版本的自定义归档
	rec := uploadMultipart(t, h, "jdk", "", "", "OpenJDK21U-jdk_x64_linux_hotspot_21.0.5_11.tar.gz", []byte("linux-jdk"))
	if rec.Code != http.StatusOK {
		t.Fatalf("上传 jdk 失败: %d %s", rec.Code, rec.Body.String())
	}
	uploadMultipart(t, h, "jdk", "", "", "OpenJDK21U-jdk_x64_windows_hotspot_21.0.5_11.zip", []byte("win-jdk"))
	uploadMultipart(t, h, "jdk", "", "", "my-custom-runtime.tar.gz", []byte("custom"))

	// 下载与伴随 .sha256
	req := httptest.NewRequest(http.MethodGet, "/mirror/jdk/OpenJDK21U-jdk_x64_linux_hotspot_21.0.5_11.tar.gz", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "linux-jdk" {
		t.Fatalf("下载 jdk 失败: %d %q", rec.Code, rec.Body.String())
	}

	// 浏览页与首页展示
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/browse/jdk/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "21.0.5") || !strings.Contains(rec.Body.String(), "my-custom-runtime.tar.gz") {
		t.Fatalf("jdk 浏览页内容异常: %d", rec.Code)
	}

	// 文件名 + deps 扩展为整版本组（仅删 21.0.5 的两个文件，保留 custom）
	body := `{"type":"jdk","name":"OpenJDK21U-jdk_x64_linux_hotspot_21.0.5_11.tar.gz","deps":true,"dryRun":false}`
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/delete", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("级联删除 jdk 失败: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, "jdk", "OpenJDK21U-jdk_x64_windows_hotspot_21.0.5_11.zip")); !os.IsNotExist(err) {
		t.Error("同版本组 windows 归档应一并删除")
	}
	if _, err := os.Stat(filepath.Join(root, "jdk", "my-custom-runtime.tar.gz")); err != nil {
		t.Error("无关的自定义归档不应被删")
	}

	// 自定义归档按文件名可单删
	body = `{"type":"jdk","name":"my-custom-runtime.tar.gz","deps":false,"dryRun":false}`
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/delete", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("删除自定义 jdk 失败: %d %s", rec.Code, rec.Body.String())
	}
}

func TestMavenProtocolChecksumMetadataSnapshotAndPut(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "maven"), 0o755)
	s := New(Config{Root: root})
	h := s.Handler()

	// 1. 上传 Release 构件（拒绝直接上传 .sha1）
	jarData := []byte("release-jar-content")
	rec := uploadMultipart(t, h, "maven", "org.apache.commons:commons-lang3", "3.14.0", "commons-lang3-3.14.0.jar.sha1", []byte("xxx"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("校验和文件应拒绝直接上传，实际 %d", rec.Code)
	}
	rec = uploadMultipart(t, h, "maven", "org.apache.commons:commons-lang3", "3.14.0", "commons-lang3-3.14.0.jar", jarData)
	if rec.Code != http.StatusOK {
		t.Fatalf("上传 maven jar 失败: %d %s", rec.Code, rec.Body.String())
	}
	// Release 同名异内容必须 409
	rec = uploadMultipart(t, h, "maven", "org.apache.commons:commons-lang3", "3.14.0", "commons-lang3-3.14.0.jar", []byte("other"))
	if rec.Code != http.StatusConflict {
		t.Fatalf("Release 异内容应返回 409，实际 %d", rec.Code)
	}

	// 2. 自动按需计算 .sha1 / .md5，且支持 HEAD
	wantSHA1 := sha1.Sum(jarData)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/mirror/maven/org/apache/commons/commons-lang3/3.14.0/commons-lang3-3.14.0.jar.sha1", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != hex.EncodeToString(wantSHA1[:]) {
		t.Fatalf(".sha1 返回不符: %d %q", rec.Code, rec.Body.String())
	}
	wantMD5 := md5.Sum(jarData)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/mirror/maven/org/apache/commons/commons-lang3/3.14.0/commons-lang3-3.14.0.jar.md5", nil))
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != "32" {
		t.Fatalf("HEAD .md5 返回不符: code=%d body=%d cl=%s", rec.Code, rec.Body.Len(), rec.Header().Get("Content-Length"))
	}
	_ = wantMD5

	// 3. 动态合成 artifact 级 maven-metadata.xml 及其 .sha1
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/mirror/maven/org/apache/commons/commons-lang3/maven-metadata.xml", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<release>3.14.0</release>") {
		t.Fatalf("artifact metadata 异常: %d %s", rec.Code, rec.Body.String())
	}

	// 4. mvn deploy (PUT) 发布 -SNAPSHOT + 覆盖更新并刷新旧 .sha1 缓存
	snapURL := "/mirror/maven/com/example/demo/1.0.0-SNAPSHOT/demo-1.0.0-SNAPSHOT.jar"
	req := httptest.NewRequest(http.MethodPut, snapURL, strings.NewReader("snap-v1"))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("PUT SNAPSHOT 失败: %d %s", rec.Code, rec.Body.String())
	}
	// PUT 伴随 .sha1 与 artifact 级 metadata 应返回 200
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, snapURL+".sha1", strings.NewReader("ignored")))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT .sha1 应返回 200，实际 %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/mirror/maven/com/example/demo/maven-metadata.xml", strings.NewReader("<metadata/>")))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT artifact metadata 应返回 200，实际 %d", rec.Code)
	}
	// 先触发缓存 .sha1，再覆盖写入 snap-v2，验证 .sha1 同步刷新
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, snapURL+".sha1", nil))
	oldHash := rec.Body.String()
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, snapURL, strings.NewReader("snap-v2")))
	if rec.Code != http.StatusCreated {
		t.Fatalf("覆盖 PUT SNAPSHOT 失败: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, snapURL+".sha1", nil))
	wantNew := sha1.Sum([]byte("snap-v2"))
	if rec.Body.String() == oldHash || rec.Body.String() != hex.EncodeToString(wantNew[:]) {
		t.Fatalf("SNAPSHOT 覆盖后 .sha1 未刷新: old=%s got=%s", oldHash, rec.Body.String())
	}

	// 5. 时间戳 SNAPSHOT 自动合成版本级 maven-metadata.xml
	tsURL := "/mirror/maven/com/example/ts/1.0.0-SNAPSHOT/ts-1.0.0-20261229.101500-2.jar"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, tsURL, strings.NewReader("ts-jar")))
	if rec.Code != http.StatusCreated {
		t.Fatalf("PUT 时间戳 SNAPSHOT 失败: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/mirror/maven/com/example/ts/1.0.0-SNAPSHOT/maven-metadata.xml", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<timestamp>20261229.101500</timestamp>") {
		t.Fatalf("时间戳 SNAPSHOT metadata 合成异常: %d %s", rec.Code, rec.Body.String())
	}
}

func TestMavenNestedGroupIDAndCascadeDelete(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "maven"), 0o755)
	s := New(Config{Root: root})
	h := s.Handler()

	// 构造嵌套 groupId：org.foo:bar 与 org.foo.bar:baz 并存
	// 且 org.foo:bar 依赖 org.dep:only-bar 与 org.dep:shared；
	// org.foo.bar:baz 也依赖 org.dep:shared。
	barPOM := `<project><groupId>org.foo</groupId><artifactId>bar</artifactId><version>1.0</version>
		<dependencies>
			<dependency><groupId>org.dep</groupId><artifactId>only-bar</artifactId><version>1.0</version></dependency>
			<dependency><groupId>org.dep</groupId><artifactId>shared</artifactId><version>1.0</version></dependency>
		</dependencies></project>`
	bazPOM := `<project><groupId>org.foo.bar</groupId><artifactId>baz</artifactId><version>1.0</version>
		<dependencies>
			<dependency><groupId>org.dep</groupId><artifactId>shared</artifactId><version>1.0</version></dependency>
		</dependencies></project>`

	uploadMultipart(t, h, "maven", "org.foo:bar", "1.0", "bar-1.0.pom", []byte(barPOM))
	uploadMultipart(t, h, "maven", "org.foo:bar", "1.0", "bar-1.0.jar", []byte("bar"))
	uploadMultipart(t, h, "maven", "org.foo.bar:baz", "1.0", "baz-1.0.pom", []byte(bazPOM))
	uploadMultipart(t, h, "maven", "org.dep:only-bar", "1.0", "only-bar-1.0.jar", []byte("only"))
	uploadMultipart(t, h, "maven", "org.dep:shared", "1.0", "shared-1.0.jar", []byte("shared"))

	// 列表页必须同时发现 org.foo:bar 与 org.foo.bar:baz
	rows, err := s.listMavenArtifacts()
	if err != nil {
		t.Fatalf("listMavenArtifacts 失败: %v", err)
	}
	if len(rows) != 4 {
		t.Fatalf("期望发现 4 个构件，实际 %d: %+v", len(rows), rows)
	}

	// 详情页可达
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/browse/maven/org.foo:bar/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "bar-1.0.jar") {
		t.Fatalf("maven 详情页异常: %d", rec.Code)
	}

	// 级联删除 org.foo:bar：应删除 org.foo:bar 与 org.dep:only-bar，
	// 但必须完整保留嵌套子 groupId org.foo.bar:baz 以及共享依赖 org.dep:shared！
	delBody := `{"type":"maven","name":"org.foo:bar","deps":true,"dryRun":false}`
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/delete", strings.NewReader(delBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("级联删除 maven 失败: %d %s", rec.Code, rec.Body.String())
	}
	var res deleteResult
	raw, _ := io.ReadAll(rec.Body)
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("解析删除结果失败: %v", err)
	}
	if len(res.Cascades) != 1 || res.Cascades[0].Name != "org.dep:only-bar" {
		t.Fatalf("级联清单应只含 org.dep:only-bar，实际 %+v", res.Cascades)
	}
	if _, err := os.Stat(filepath.Join(root, "maven", "org", "foo", "bar", "baz", "1.0", "baz-1.0.pom")); err != nil {
		t.Fatal("嵌套子 groupId org.foo.bar:baz 被误删！")
	}
	if _, err := os.Stat(filepath.Join(root, "maven", "org", "dep", "shared", "1.0", "shared-1.0.jar")); err != nil {
		t.Fatal("共享依赖 org.dep:shared 被误删！")
	}
	if _, err := os.Stat(filepath.Join(root, "maven", "org", "foo", "bar", "1.0")); !os.IsNotExist(err) {
		t.Fatal("org.foo:bar 的 1.0 目录未被删除")
	}
}
