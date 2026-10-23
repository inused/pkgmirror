// Package paths 解析运行时的默认路径：便携部署（二进制与配置、数据同目录
// 拷贝）时，无论从哪个目录启动都能找到默认配置文件。
package paths

import (
	"os"
	"path/filepath"
)

// ExeDir 返回二进制所在目录。
//
// 获取失败（极罕见）时回退当前工作目录，保证返回值恒可用。
//
//	@return string 二进制目录的绝对或相对路径。
func ExeDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	// macOS 上可执行文件可能经符号链接安置，取真实路径所在的目录
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return filepath.Dir(exe)
}

// FindConfig 按探测链查找默认配置文件：当前目录优先，其次二进制目录。
//
// 命令行/脚本 cd 到目录执行（现有部署方式）命中当前目录，行为不变；
// 双击、systemd 等 CWD 不可控的场景命中二进制目录，便携目录整体拷贝
// 即可用。两处都不存在时返回当前目录下的名字（调用方按不存在处理，
// 与无探测时行为一致）。
//
//	@param name string 配置文件名（如 server.toml）。
//	@return string 实际路径：命中的探测结果，或当前目录下的名字。
func FindConfig(name string) string {
	if _, err := os.Stat(name); err == nil {
		return name
	}
	p := filepath.Join(ExeDir(), name)
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return name
}
