package main

import (
	"fmt"
	"strings"
)

type auditCase struct {
	ID       string `json:"id"`
	Group    string `json:"group"`
	Expected string `json:"expected"`
	Source   string `json:"source"`
	Test     string `json:"test"`
}

var catalog = []auditCase{
	{"T01", "tunnel", "HTTP 请求经 Relay 和 Agent 到达上游，客户端收到预期状态和响应头", "internal/proxy/integration_test.go", "TestRelayAgentHTTPIntegration"},
	{"T02", "tunnel", "WebSocket 双向转发，客户端收到上游回显", "internal/proxy/integration_test.go", "TestRelayAgentWebSocketIntegration"},
	{"T03", "tunnel", "路由只把请求转发到分配的 Agent", "internal/proxy/integration_test.go", "TestRelayRoutesToAssignedAgent"},
	{"T04", "tunnel", "心跳失效后关闭会话，并且只记录一次失败", "internal/proxy/relay_heartbeat_test.go", "TestTunnelHeartbeatFailureLogsOnceAndClosesSession"},
	{"D01", "desktop", "Desktop 注册后能建立隧道，公网 WebSocket 消息到达 Desktop 并往返", "internal/desktop/server_test.go", "TestDesktopRegistrationTunnelWebSocketIntegration"},
	{"D02", "desktop", "过期身份无法建立隧道，新连接替换同一 Desktop 的旧连接", "internal/proxy/integration_test.go", "TestRelayDesktopIdentityExpiryAndConnectionReplacement"},
	{"D03", "desktop", "凭据路由返回目标 Desktop 上传的凭据，并按账号隔离", "internal/desktop/account_routes_test.go", "TestAccountCredentialUsesUploadedIdentityAndIsolatesDesktops"},
	{"W01", "webapp", "WebApp 注册后，公网 HTTP 请求和响应经 Desktop 隧道往返", "internal/desktop/server_test.go", "TestDesktopRegistrationWebAppHTTPIntegration"},
	{"W02", "webapp", "WebApp 注册后，公网 WebSocket 消息经 Desktop 隧道往返", "internal/desktop/server_test.go", "TestDesktopRegistrationWebAppWebSocketIntegration"},
	{"A01", "attachment", "上传转给目标 Desktop，Desktop 可凭临时 ticket 拉取原始字节", "internal/proxy/upload_test.go", "TestRelayUploadForwardsToDesktopAndServesPull"},
	{"A02", "attachment", "Desktop 回推资源后，客户端收到原始字节和对应的 SHA-256", "internal/proxy/resource_test.go", "TestRelayResourceRequestsDesktopAndReturnsPushedFile"},
	{"A03", "attachment", "回推校验 ticket 和文件大小，支持省略文件名请求头", "internal/proxy/resource_test.go", "TestRelayPushValidatesTicketExpiryAndSizeWithoutFileNameHeader"},
	{"S01", "share", "对话分享可以创建、列出和公开读取，到期或撤销后不可访问", "internal/desktop/conversation_shares_test.go", "TestConversationShareAPICreateReadExpireAndRevoke"},
	{"S02", "share", "一次性分享只允许第一个浏览器会话领取", "internal/desktop/conversation_shares_test.go", "TestConversationShareSingleUseGETClaimsOneBrowserSession"},
	{"S03", "share", "永久分享的附件可预览和下载，校验内容完整性，撤销后拒绝访问并清理文件", "internal/desktop/conversation_share_upload_test.go", "TestConversationSharePermanentReadsFrozenAttachmentUntilRevoked"},
}

func selectCases(filter string) ([]auditCase, error) {
	if filter == "" {
		return catalog, nil
	}
	selected := make(map[string]bool)
	for _, selector := range strings.Split(filter, ",") {
		selector = strings.TrimSpace(selector)
		found := false
		for _, c := range catalog {
			if strings.EqualFold(c.ID, selector) || c.Group == selector {
				selected[c.ID] = true
				found = true
			}
		}
		if !found {
			return nil, fmt.Errorf("unknown case or group %q", selector)
		}
	}
	var cases []auditCase
	for _, c := range catalog {
		if selected[c.ID] {
			cases = append(cases, c)
		}
	}
	return cases, nil
}
