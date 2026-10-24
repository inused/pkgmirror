package main

import (
	"reflect"
	"testing"
)

// TestDownloadFlagAliases 验证短参数与长参数共享同一变量（pflag 一体注册）：
// 任一写法设置的值即为该选项最终值，长短混用时后出现的生效。
func TestDownloadFlagAliases(t *testing.T) {
	f := newDownloadFlags("pypi")
	// --python 及其短参数 -P 在 pypi 子命令注册，此处按同样方式注册以验证
	pythons := f.fs.StringP("python", "P", "", "")
	f.fs.Parse([]string{
		"-i", "http://idx", "--index-url", "http://idx2",
		"-R", "http://reg", "-p", "windows",
		"-g", "http://gh", "-x", "http://px", "-P", "3.12",
	})
	if *f.indexURL != "http://idx2" {
		t.Errorf("-i 与 --index-url 混用时应后写生效，实际 %s", *f.indexURL)
	}
	if *f.registry != "http://reg" {
		t.Errorf("-R 应设置 --registry 的值，实际 %s", *f.registry)
	}
	if *f.platforms != "windows" {
		t.Errorf("-p 应设置 --platform 的值，实际 %s", *f.platforms)
	}
	if *f.githubPrefix != "http://gh" {
		t.Errorf("-g 应设置 --github-prefix 的值，实际 %s", *f.githubPrefix)
	}
	if *f.proxy != "http://px" {
		t.Errorf("-x 应设置 --proxy 的值，实际 %s", *f.proxy)
	}
	if *pythons != "3.12" {
		t.Errorf("-P 应设置 --python 的值，实际 %s", *pythons)
	}
}

// TestDownloadFlagsInterspersed 验证选项写在位置参数前后均被解析（pflag
// interspersed 默认开启，替代原先的自写参数重排），位置参数顺序保留。
func TestDownloadFlagsInterspersed(t *testing.T) {
	f := newDownloadFlags("python")
	all := f.fs.Bool("all", false, "")
	f.fs.Parse([]string{"3.12", "-p", "linux", "--all", "3.13.1"})
	if *f.platforms != "linux" || !*all {
		t.Errorf("位置参数后的选项未被解析：platform=%s all=%v", *f.platforms, *all)
	}
	if args := f.fs.Args(); !reflect.DeepEqual(args, []string{"3.12", "3.13.1"}) {
		t.Errorf("位置参数应保持原顺序，实际 %v", args)
	}
}

// TestDownloadNodeLtsExclusive 验证 --lts 与版本参数互斥、两者全缺时报错，
// 校验发生在任何网络请求之前。
func TestDownloadNodeLtsExclusive(t *testing.T) {
	if err := runDownloadNode([]string{"22", "--lts"}); err == nil {
		t.Error("版本与 --lts 同时给出应报错")
	}
	if err := runDownloadNode([]string{}); err == nil {
		t.Error("无目标应报错")
	}
	// 合法输入（如 "22"）会走到真实下载，不在单测中触网，行为由冒烟覆盖
}
