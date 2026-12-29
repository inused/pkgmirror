package client

import (
	"crypto/sha1"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pkgmirror/internal/jdk"
	"pkgmirror/internal/manifest"
	"pkgmirror/internal/maven"
)

func TestRunDownloadJDKFromDir(t *testing.T) {
	srcDir := t.TempDir()
	sub := filepath.Join(srcDir, "jdk21")
	os.MkdirAll(sub, 0o755)
	os.WriteFile(filepath.Join(sub, "jdk-21.0.5_linux-x64_bin.tar.gz"), []byte("oracle-jdk"), 0o644)
	os.WriteFile(filepath.Join(sub, "jdk-21.0.5_linux-x64_bin.tar.gz.sha256"), []byte("ignored"), 0o644)

	outDir := t.TempDir()
	err := RunDownloadJDK(DownloadJDKOptions{
		DownloadCommon: DownloadCommon{OutDir: outDir, Version: "0.1.0"},
		FromDir:        srcDir,
	})
	if err != nil {
		t.Fatalf("RunDownloadJDK --from-dir 失败: %v", err)
	}
	m, err := manifest.Load(outDir)
	if err != nil {
		t.Fatalf("manifest.Load 失败: %v", err)
	}
	if len(m.Files) != 1 || m.Files[0].Type != "jdk" || m.Files[0].Filename != "jdk-21.0.5_linux-x64_bin.tar.gz" {
		t.Fatalf("清单条目不符: %+v", m.Files)
	}
}

func TestRunDownloadJDKAdoptium(t *testing.T) {
	archiveData := []byte("temurin-jdk-21-bytes")
	tmpFile := filepath.Join(t.TempDir(), "a")
	os.WriteFile(tmpFile, archiveData, 0o644)
	wantSHA, _, _ := fileHashAndSize(tmpFile)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/assets/feature_releases/21/ga"):
			w.Write([]byte(`[{"release_name":"jdk-21.0.5+11","version_data":{"major":21,"minor":0,"security":5},"binaries":[{"os":"linux","architecture":"x64","image_type":"jdk","package":{"name":"OpenJDK21U-jdk_x64_linux_hotspot_21.0.5_11.tar.gz","link":"` + srv.URL + `/dl/jdk21.tar.gz","checksum":"` + wantSHA + `","size":20}}]}]`))
		case r.URL.Path == "/dl/jdk21.tar.gz":
			w.Write(archiveData)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	spec, _ := jdk.ParseSpec("21")
	outDir := t.TempDir()
	err := RunDownloadJDK(DownloadJDKOptions{
		DownloadCommon: DownloadCommon{OutDir: outDir, Version: "0.1.0", Platforms: []string{"linux"}, Archs: []string{"x86_64"}},
		Versions:       []jdk.Spec{spec},
		APIBase:        srv.URL,
	})
	if err != nil {
		t.Fatalf("RunDownloadJDK Adoptium 失败: %v", err)
	}
	m, err := manifest.Load(outDir)
	if err != nil || len(m.Files) != 1 || m.Files[0].SHA256 != wantSHA {
		t.Fatalf("Adoptium 清单不符: %+v err=%v", m.Files, err)
	}
}

func TestRunDownloadMavenDirectWithSourcesAndJavadoc(t *testing.T) {
	pomData := []byte(`<project><groupId>com.example</groupId><artifactId>demo</artifactId><version>1.2.0</version></project>`)
	jarData := []byte("jar-bytes")
	srcData := []byte("sources-bytes")
	jarSum := sha1.Sum(jarData)
	srcSum := sha1.Sum(srcData)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/com/example/demo/maven-metadata.xml":
			w.Write([]byte(`<metadata><groupId>com.example</groupId><artifactId>demo</artifactId><versioning><release>1.2.0</release></versioning></metadata>`))
		case "/com/example/demo/1.2.0/demo-1.2.0.pom":
			w.Write(pomData)
		case "/com/example/demo/1.2.0/demo-1.2.0.jar":
			w.Write(jarData)
		case "/com/example/demo/1.2.0/demo-1.2.0.jar.sha1":
			w.Write([]byte(hex.EncodeToString(jarSum[:])))
		case "/com/example/demo/1.2.0/demo-1.2.0-sources.jar":
			w.Write(srcData)
		case "/com/example/demo/1.2.0/demo-1.2.0-sources.jar.sha1":
			w.Write([]byte(hex.EncodeToString(srcSum[:])))
		default:
			// javadoc 返回 404，应静默跳过
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	coord, _ := maven.ParseCoordSpec("com.example:demo")
	outDir := t.TempDir()
	err := RunDownloadMaven(DownloadMavenOptions{
		DownloadCommon: DownloadCommon{OutDir: outDir, Version: "0.1.0", MavenRepoURL: srv.URL},
		Coords:         []maven.CoordSpec{coord},
		NoDeps:         true,
		Sources:        true,
		Javadoc:        true,
	})
	if err != nil {
		t.Fatalf("RunDownloadMaven --no-deps 失败: %v", err)
	}
	m, err := manifest.Load(outDir)
	if err != nil {
		t.Fatalf("manifest.Load 失败: %v", err)
	}
	if len(m.Files) != 3 {
		t.Fatalf("期望 pom + jar + sources 共 3 个文件（javadoc 404 跳过），实际 %d: %+v", len(m.Files), m.Files)
	}
	for _, f := range m.Files {
		if f.Type != "maven" || f.Name != "com.example:demo" || f.Tag != "1.2.0" {
			t.Errorf("清单字段异常: %+v", f)
		}
	}
}

func TestRunDownloadMavenFromRepo(t *testing.T) {
	repo := t.TempDir()
	d := filepath.Join(repo, "org", "example", "lib", "2.0.0")
	os.MkdirAll(d, 0o755)
	os.WriteFile(filepath.Join(d, "lib-2.0.0.pom"), []byte("<project/>"), 0o644)
	os.WriteFile(filepath.Join(d, "lib-2.0.0.jar"), []byte("jar"), 0o644)
	os.WriteFile(filepath.Join(d, "lib-2.0.0-sources.jar"), []byte("src"), 0o644)
	os.WriteFile(filepath.Join(d, "_remote.repositories"), []byte("noise"), 0o644)

	outDir := t.TempDir()
	err := RunDownloadMaven(DownloadMavenOptions{
		DownloadCommon: DownloadCommon{OutDir: outDir, Version: "0.1.0"},
		FromRepo:       repo,
	})
	if err != nil {
		t.Fatalf("RunDownloadMaven --from-repo 失败: %v", err)
	}
	m, err := manifest.Load(outDir)
	if err != nil || len(m.Files) != 3 {
		t.Fatalf("from-repo 清单异常: %+v err=%v", m.Files, err)
	}
}

func TestParseMvnDepListAndTempSettings(t *testing.T) {
	raw := `
The following files have been resolved:
   org.apache.commons:commons-lang3:jar:3.14.0:compile -- module org.apache.commons.lang3
   io.netty:netty-transport-native-epoll:jar:linux-x86_64:4.1.100.Final:compile
   com.example:snap:jar:1.0.0-SNAPSHOT:runtime
`
	gavs := parseMvnDepList(raw)
	if len(gavs) != 3 {
		t.Fatalf("期望解析 3 个 GAV，实际 %d: %+v", len(gavs), gavs)
	}
	if gavs[1].ArtifactID != "netty-transport-native-epoll" || gavs[1].Version != "4.1.100.Final" {
		t.Errorf("带 classifier 的 6 段格式解析异常: %+v", gavs[1])
	}

	settings := filepath.Join(t.TempDir(), "settings.xml")
	if err := writeTempMavenSettings(settings, "https://maven.aliyun.com/repository/public", "http://u:p@127.0.0.1:7890"); err != nil {
		t.Fatalf("writeTempMavenSettings 失败: %v", err)
	}
	data, _ := os.ReadFile(settings)
	text := string(data)
	for _, want := range []string{"maven.aliyun.com/repository/public", "<host>127.0.0.1</host>", "<port>7890</port>", "<username>u</username>"} {
		if !strings.Contains(text, want) {
			t.Errorf("临时 settings.xml 缺少 %q:\n%s", want, text)
		}
	}
}
