package jdk

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseSpec(t *testing.T) {
	cases := []struct {
		in      string
		want    Spec
		wantStr string
		wantErr bool
	}{
		{"21", Spec{Major: 21, Minor: -1, Security: -1}, "21", false},
		{"21.0", Spec{Major: 21, Minor: 0, Security: -1}, "21.0", false},
		{"21.0.5", Spec{Major: 21, Minor: 0, Security: 5}, "21.0.5", false},
		{"8", Spec{Major: 8, Minor: -1, Security: -1}, "8", false},
		{"8u432", Spec{Major: 8, Minor: 0, Security: 432}, "8u432", false},
		{"1.8.0_432", Spec{Major: 8, Minor: 0, Security: 432}, "8u432", false},
		{"1.8", Spec{Major: 8, Minor: 0, Security: -1}, "8.0", false},
		{"7", Spec{}, "", true},
		{"abc", Spec{}, "", true},
		{"21.0.5.1", Spec{}, "", true},
		{"", Spec{}, "", true},
	}
	for _, tc := range cases {
		got, err := ParseSpec(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseSpec(%q) 期望报错，实际 %+v", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseSpec(%q) 意外报错: %v", tc.in, err)
			continue
		}
		if got != tc.want || got.String() != tc.wantStr {
			t.Errorf("ParseSpec(%q) = %+v (%q)，期望 %+v (%q)", tc.in, got, got.String(), tc.want, tc.wantStr)
		}
	}
}

func TestSelectAdoptium(t *testing.T) {
	raw := `[
		{
			"release_name": "jdk-21.0.4+7",
			"version_data": {"major": 21, "minor": 0, "security": 4, "patch": 0},
			"binaries": [
				{"os": "linux", "architecture": "x64", "image_type": "jdk", "package": {"name": "OpenJDK21U-jdk_x64_linux_hotspot_21.0.4_7.tar.gz", "link": "https://example.com/21.0.4.tar.gz", "checksum": "aaaa", "size": 100}}
			]
		},
		{
			"release_name": "jdk-21.0.5+11",
			"version_data": {"major": 21, "minor": 0, "security": 5, "patch": 0},
			"binaries": [
				{"os": "linux", "architecture": "x64", "image_type": "jdk", "package": {"name": "OpenJDK21U-jdk_x64_linux_hotspot_21.0.5_11.tar.gz", "link": "https://example.com/linux-x64.tar.gz", "checksum": "BBBB", "size": 200}},
				{"os": "mac", "architecture": "aarch64", "image_type": "jdk", "package": {"name": "OpenJDK21U-jdk_aarch64_mac_hotspot_21.0.5_11.tar.gz", "link": "https://example.com/mac-arm64.tar.gz", "checksum": "cccc", "size": 210}},
				{"os": "windows", "architecture": "x64", "image_type": "jdk", "package": {"name": "OpenJDK21U-jdk_x64_windows_hotspot_21.0.5_11.zip", "link": "https://example.com/win-x64.zip", "checksum": "dddd", "size": 220}},
				{"os": "windows", "architecture": "x64", "image_type": "jdk", "package": {"name": "OpenJDK21U-jdk_x64_windows_hotspot_21.0.5_11.msi", "link": "https://example.com/win-x64.msi", "checksum": "eeee", "size": 230}},
				{"os": "aix", "architecture": "ppc64", "image_type": "jdk", "package": {"name": "OpenJDK21U-jdk_ppc64_aix_hotspot_21.0.5_11.tar.gz", "link": "https://example.com/aix.tar.gz", "checksum": "ffff", "size": 240}}
			]
		}
	]`
	rls, err := ParseReleases(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("ParseReleases 失败: %v", err)
	}
	spec, _ := ParseSpec("21")
	files, err := Select(rls, spec, nil, nil)
	if err != nil {
		t.Fatalf("Select 默认白名单失败: %v", err)
	}
	if len(files) != 3 {
		t.Fatalf("期望 3 个主流压缩包（排除 msi 与 aix），实际 %d: %+v", len(files), files)
	}
	if files[1].SHA256 != "bbbb" {
		t.Errorf("checksum 应转小写，实际 %q", files[1].SHA256)
	}

	// 平台别名过滤：darwin -> mac，arm64 -> aarch64
	macOnly, err := Select(rls, spec, []string{"darwin"}, []string{"arm64"})
	if err != nil || len(macOnly) != 1 || macOnly[0].OS != "mac" {
		t.Fatalf("darwin/arm64 过滤异常: %+v err=%v", macOnly, err)
	}

	// 精确历史版本 21.0.4
	specOld, _ := ParseSpec("21.0.4")
	oldFiles, err := Select(rls, specOld, []string{"linux"}, []string{"x86_64"})
	if err != nil || len(oldFiles) != 1 || oldFiles[0].Version != "21.0.4" {
		t.Fatalf("精确版本 21.0.4 选择异常: %+v err=%v", oldFiles, err)
	}
}

func TestVersionOfAndMatch(t *testing.T) {
	cases := []struct {
		file string
		want string
	}{
		{"OpenJDK21U-jdk_x64_linux_hotspot_21.0.5_11.tar.gz", "21.0.5"},
		{"OpenJDK21U-jdk_x64_linux_hotspot_21.0.5_11.tar.gz.sha256", "21.0.5"},
		{"OpenJDK8U-jdk_x64_linux_hotspot_8u432b06.tar.gz", "8u432"},
		{"jdk-8u431-linux-x64.tar.gz", "8u431"},
		{"jdk-21.0.5_linux-x64_bin.tar.gz", "21.0.5"},
		{"jdk-17_windows-x64_bin.zip", "17"},
		{"amazon-corretto-21.0.5.11.1-linux-x64.tar.gz", "21.0.5"},
		{"zulu21.38.21-ca-jdk21.0.5-linux_x64.tar.gz", "21.0.5"},
		{"graalvm-jdk-21.0.5_linux-x64_bin.tar.gz", "21.0.5"},
		{"my-custom-runtime.tar.gz", ""},
	}
	for _, tc := range cases {
		if got := VersionOf(tc.file); got != tc.want {
			t.Errorf("VersionOf(%q) = %q，期望 %q", tc.file, got, tc.want)
		}
	}

	if !VersionArgMatch("21", "21.0.5") || !VersionArgMatch("21.0", "21.0.5") || !VersionArgMatch("21.0.5", "21.0.5") {
		t.Error("21 系列前缀/精确匹配失败")
	}
	if !VersionArgMatch("8", "8u432") || !VersionArgMatch("8u432", "8u432") || VersionArgMatch("8", "18.0.1") {
		t.Error("8u 系列匹配失败")
	}
	if CompareVersion("21.0.5", "8u432") <= 0 || CompareVersion("21.0.5", "21.0.4") <= 0 {
		t.Error("CompareVersion 排序异常")
	}
}

func TestScanDir(t *testing.T) {
	dir := t.TempDir()
	sub1 := filepath.Join(dir, "jdk17")
	sub2 := filepath.Join(dir, "jdk21")
	os.MkdirAll(sub1, 0o755)
	os.MkdirAll(sub2, 0o755)
	os.WriteFile(filepath.Join(sub1, "jdk-17.0.13_linux-x64_bin.tar.gz"), []byte("a"), 0o644)
	os.WriteFile(filepath.Join(sub1, "jdk-17.0.13_linux-x64_bin.tar.gz.sha256"), []byte("h"), 0o644)
	os.WriteFile(filepath.Join(sub1, ".DS_Store"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(sub2, "OpenJDK21U-jdk_x64_linux_hotspot_21.0.5_11.tar.gz"), []byte("b"), 0o644)

	files, err := ScanDir(dir)
	if err != nil {
		t.Fatalf("ScanDir 失败: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("期望收录 2 个归档，实际 %d: %v", len(files), files)
	}

	// 同名冲突报错
	os.WriteFile(filepath.Join(sub2, "jdk-17.0.13_linux-x64_bin.tar.gz"), []byte("dup"), 0o644)
	if _, err := ScanDir(dir); err == nil {
		t.Fatal("同名文件冲突应报错")
	}
}
