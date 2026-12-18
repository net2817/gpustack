package modelctl

// source_adapter.go：把 internal/sources 的远程源实现（hf:// ms:// s3://）接到 Repo.Fetcher。
//
// 职责只有一个：方案分发与契约换算——
//   - file:// 保留 defaultFetcher（本地复制 + sha256，行为与历史版本一致）
//   - 其余 scheme 交给 sources.Fetch（清单→并发下载→sha256 聚合，含 S3 SigV4）
//   - sources 返回字节数；Repo 侧契约是 MB（0 归 1，避免展示假象）
//
// 未配置远程源时（Options 零值也可用）：hf/ms 走官方默认端点，s3 需 AWS_* 环境变量；
// 离线环境下下载失败即为明确报错（不吞错、不重试到模糊状态）。

import (
	"strings"

	"ai-stack-cloud/internal/sources"
)

// SourcesFetcher 生成可注入 Repo.Fetcher 的适配函数。
func SourcesFetcher(opts sources.Options) func(source, destDir string) (int64, string, error) {
	return func(source, destDir string) (int64, string, error) {
		if strings.HasPrefix(source, "file://") {
			return defaultFetcher(source, destDir)
		}
		res, err := sources.Fetch(source, destDir, opts)
		if err != nil {
			return 0, "", err
		}
		mb := res.SizeBytes >> 20
		if mb == 0 && res.SizeBytes > 0 {
			mb = 1
		}
		return mb, res.Sha256, nil
	}
}
