package middleware

import "strings"

// 本文件从 kiss-kedaya/sub2api 的 internal/pkg/ipnotice/sharing.go 移植需要的
// 最小判定：网关路径别名层只对“真实计费网关端点”做改写，避免把面板/静态资源/
// 健康检查/SPA 页面误当成协议路径。原包其余功能（IP 共享检测）不需要，不随本功能移植。

// gatewayBusinessPathPrefixes 是带鉴权的网关 API 根路径。命中即代表真实网关调用，
// 而不是基础设施流量。
var gatewayBusinessPathPrefixes = []string{
	"/v1/",                // OpenAI/Anthropic 兼容网关
	"/v1beta/",            // Gemini 兼容网关
	"/api/v3/",            // Ark 兼容网关
	"/anthropic/",         // Anthropic 兼容网关
	"/antigravity/",       // Antigravity 网关
	"/backend-api/codex/", // Codex 直连网关
}

// gatewayBusinessRootPaths 是不带版本段的根级别名（routes.RegisterGatewayRoutes 的
// rootRoute 注册）。按路径段边界匹配，不做松散子串匹配。
var gatewayBusinessRootPaths = []string{
	"/responses",    // OpenAI Responses 根别名（含 /responses/*subpath）
	"/alpha/search", // OpenAI Alpha Search 根别名
	"/models",       // 模型发现根别名
	"/messages",     // Anthropic Messages 根别名（含 /messages/count_tokens）
	"/chat/completions",
	"/embeddings",
	"/images/generations",
	"/images/edits",
	"/images/tasks",
	"/videos",
	"/tts",
	"/stt",
	"/custom-voices",
	"/realtime",
	"/web_search",
	"/x_search",
}

// isGatewayBusinessPath 判断 path 是否属于网关业务路径。
func isGatewayBusinessPath(path string) bool {
	if path == "" {
		return false
	}
	for _, prefix := range gatewayBusinessPathPrefixes {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	// 根前缀的精确命中（"/v1"）当前未必注册路由，也按业务路径处理，
	// 以免将来出现别名时被静默放过。
	trimmed := strings.TrimSuffix(path, "/")
	for _, prefix := range gatewayBusinessPathPrefixes {
		if trimmed == strings.TrimSuffix(prefix, "/") {
			return true
		}
	}
	for _, root := range gatewayBusinessRootPaths {
		if path == root || strings.HasPrefix(path, root+"/") {
			return true
		}
	}
	return false
}
