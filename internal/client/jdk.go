package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"

	"pkgmirror/internal/jdk"
	"pkgmirror/internal/manifest"
)

// DownloadJDKOptions 是 download jdk 子命令的输入。
type DownloadJDKOptions struct {
	DownloadCommon
	// Versions 是命令行位置参数解析出的目标 JDK 版本（如 17、21、21.0.5、8u432），
	// 从 Adoptium 官方 API 自动下载；与 FromDir 互斥。
	Versions []jdk.Spec
	// FromDir 是用户手工下载 JDK 归档的本地目录（支持含子目录的批量存放），
	// 直接扫描收录进 downloads/jdk/ 与 manifest.json，不联网、不限厂商来源。
	FromDir string
	// APIBase 是 Adoptium API v3 根地址（默认空，使用 jdk.DefaultAPIBase；测试用）。
	APIBase string
}

// RunDownloadJDK 执行 download jdk：
//   - 指定 --from-dir 时直接扫描本地目录收录任意厂商 JDK 归档；
//   - 指定版本号时从 Adoptium 官方 API 拉取清单并下载 Temurin 便携压缩包。
//
//	@param opts DownloadJDKOptions 已解析的选项。
//	@return error 参数冲突、目录扫描、下载或校验失败的原因。
func RunDownloadJDK(opts DownloadJDKOptions) error {
	if opts.FromDir != "" && len(opts.Versions) > 0 {
		return fmt.Errorf("--from-dir 与版本参数互斥：手工目录收录只给 --from-dir，自动下载只写版本")
	}
	if opts.FromDir == "" && len(opts.Versions) == 0 {
		return fmt.Errorf("请指定 JDK 版本（如 17 或 21），或用 --from-dir 指定手工下载的 JDK 目录")
	}
	mf := newManifest(opts.Version)

	if opts.FromDir != "" {
		files, err := jdk.ScanDir(opts.FromDir)
		if err != nil {
			return err
		}
		log.Printf("从本地目录 %s 扫描到 %d 个 JDK 文件", opts.FromDir, len(files))
		for i, src := range files {
			name := filepath.Base(src)
			dest := filepath.Join(opts.OutDir, "jdk", name)
			log.Printf("[%d/%d] 收录 %s", i+1, len(files), name)
			if err := copyAndRecordJDK(src, dest, opts.OutDir, &mf); err != nil {
				return err
			}
		}
		return saveManifest(opts.OutDir, mf)
	}

	ctx := context.Background()
	client, err := newHTTPClient(opts.Proxy, httpTimeout)
	if err != nil {
		return err
	}
	// 按主版本缓存 Adoptium API 响应，同一主版本给多个精确版时只请求一次
	byMajor := map[int][]jdk.Release{}
	var selected []jdk.File
	seenFile := map[string]bool{}
	for _, spec := range opts.Versions {
		rls, ok := byMajor[spec.Major]
		if !ok {
			rls, err = fetchAdoptiumReleases(ctx, client, opts.APIBase, spec.Major)
			if err != nil {
				return err
			}
			byMajor[spec.Major] = rls
		}
		files, err := jdk.Select(rls, spec, opts.Platforms, opts.Archs)
		if err != nil {
			return err
		}
		for _, f := range files {
			if !seenFile[f.Filename] {
				seenFile[f.Filename] = true
				selected = append(selected, f)
			}
		}
	}
	log.Printf("筛选得到 %d 个 Temurin JDK 归档", len(selected))
	for i, f := range selected {
		dest := filepath.Join(opts.OutDir, "jdk", f.Filename)
		log.Printf("[%d/%d] %s", i+1, len(selected), f.Filename)
		if err := fetchAndRecord(ctx, client, applyPrefix(opts.GitHubPrefix, f.URL), dest, f.SHA256, opts.OutDir, &mf); err != nil {
			return err
		}
	}
	return saveManifest(opts.OutDir, mf)
}

// fetchAdoptiumReleases 拉取指定 JDK 主版本的 Adoptium GA 发布列表。
func fetchAdoptiumReleases(ctx context.Context, client *http.Client, apiBase string, major int) ([]jdk.Release, error) {
	u := jdk.FeatureReleasesURL(apiBase, major)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "pkgmirror/"+PkgMirrorUAVersion)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("查询 Adoptium JDK %d 清单失败（可用 --proxy 指定代理）: %w", major, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("查询 Adoptium JDK %d 清单返回 %s", major, resp.Status)
	}
	return jdk.ParseReleases(resp.Body)
}

// copyAndRecordJDK 把本地手工 JDK 文件复制到产出目录并写入 manifest。
func copyAndRecordJDK(src, dest, outDir string, mf *manifest.Manifest) error {
	sum, size, err := copyFileIfChanged(src, dest)
	if err != nil {
		return err
	}
	rel := relPath(dest, outDir)
	for _, f := range mf.Files {
		if f.Path == rel {
			return nil
		}
	}
	mf.Files = append(mf.Files, manifest.File{
		Type:     "jdk",
		Filename: filepath.Base(dest),
		Path:     rel,
		SHA256:   sum,
		Size:     size,
	})
	return nil
}

// copyFileIfChanged 把 src 复制到 dest（临时文件 + rename 原子落盘），
// 返回文件的 sha256 与字节数；若 src 与 dest 已是同一路径或目标已存在且
// sha256 一致则跳过实际拷贝，支持对同一输出目录重复增量执行。
func copyFileIfChanged(src, dest string) (sum string, size int64, err error) {
	sum, size, err = fileHashAndSize(src)
	if err != nil {
		return "", 0, fmt.Errorf("读取源文件 %s 失败: %w", src, err)
	}
	if existing, err := fileSHA256(dest); err == nil && existing == sum {
		return sum, size, nil
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return "", 0, err
	}
	in, err := os.Open(src)
	if err != nil {
		return "", 0, err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".part-*")
	if err != nil {
		return "", 0, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		return "", 0, err
	}
	if err := tmp.Close(); err != nil {
		return "", 0, err
	}
	if err := os.Rename(tmpName, dest); err != nil {
		return "", 0, err
	}
	return sum, size, nil
}

// fileHashAndSize 单次遍历计算文件的 sha256 与字节数。
func fileHashAndSize(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}
