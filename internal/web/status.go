package web

func accountStateText(state string) string {
	switch state {
	case "IDLE_LOCAL":
		return "空闲"
	case "QUEUED":
		return "等待拉取"
	case "FETCHING":
		return "正在收取"
	case "AUTH_REQUIRED":
		return "需要重新授权"
	case "BACKOFF":
		return "稍后重试"
	case "PROXY_ERROR":
		return "代理错误"
	case "STORAGE_ERROR":
		return "存储异常，稍后重试"
	case "DISABLED":
		return "已停用"
	case "":
		return "未知"
	default:
		return state
	}
}
