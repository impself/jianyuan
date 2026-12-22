// Package coding 实现编码模式的内部评测开关、读前正交排序降权与活跃度正向加权。
package coding

import (
	"fmt"
	"strings"
)

// FeatureFlags 控制四项会改变模型上下文或调用行为的智能机制。
// 仅由内部开发与评测配置加载，不暴露给普通用户界面。
type FeatureFlags struct {
	EnableContextRanking bool
	EnableKnowledge      bool
	EnableReuseGuide     bool
	EnableAIReview       bool
}

// DefaultFlags 暂定为全关（G0），待开发集六组重跑满足 S3-06 净收益条件后再定型默认组合。
func DefaultFlags() FeatureFlags {
	return FeatureFlags{}
}

// FlagsForGroup 按规格 05 的六组对照表返回单变量实验预设。
func FlagsForGroup(group string) (FeatureFlags, error) {
	switch strings.ToUpper(strings.TrimSpace(group)) {
	case "G0":
		return FeatureFlags{}, nil
	case "G1":
		return FeatureFlags{EnableKnowledge: true}, nil
	case "G2":
		return FeatureFlags{EnableContextRanking: true}, nil
	case "G2R":
		return FeatureFlags{EnableContextRanking: true, EnableReuseGuide: true}, nil
	case "G3-R":
		return FeatureFlags{EnableContextRanking: true, EnableKnowledge: true, EnableReuseGuide: true}, nil
	case "G3":
		return FeatureFlags{
			EnableContextRanking: true,
			EnableKnowledge:      true,
			EnableReuseGuide:     true,
			EnableAIReview:       true,
		}, nil
	default:
		return FeatureFlags{}, fmt.Errorf("coding: unknown experiment group %q", group)
	}
}
