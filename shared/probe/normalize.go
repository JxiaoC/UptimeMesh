package probe

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// NormalizeDomainInput 规范化用户输入(如 "https://api.example.com:8443/path"、"Example.COM."、
// "1.2.3.4:8443"、"[2001:db8::1]:443")为小写 ASCII 主机名、合法端口与可注册根域名(eTLD+1)。
// 对于纯 IP 或 localhost,rootDomain 返回空串(SSL 探测允许 IP,域名到期监控拒绝空 rootDomain)。
func NormalizeDomainInput(raw string, explicitPort int) (host string, port int, rootDomain string, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", 0, "", fmt.Errorf("主机/域名不能为空")
	}

	for _, r := range s {
		if r <= 0x20 || r == 0x7f {
			return "", 0, "", fmt.Errorf("主机/域名包含非法空白或控制字符: %q", raw)
		}
	}

	parseInput := s
	if !strings.Contains(parseInput, "://") {
		// 裸 IPv6 地址(无方括号)补上方括号供 url.Parse 识别。
		if strings.Count(parseInput, ":") > 1 && !strings.HasPrefix(parseInput, "[") {
			if ip := net.ParseIP(parseInput); ip != nil {
				parseInput = "[" + parseInput + "]"
			}
		}
		parseInput = "https://" + parseInput
	}
	u, parseErr := url.Parse(parseInput)
	if parseErr != nil {
		return "", 0, "", fmt.Errorf("无法解析目标 %q: %w", raw, parseErr)
	}

	rawHost := strings.TrimSpace(u.Hostname())
	rawHost = strings.TrimSuffix(rawHost, ".")
	rawHost = strings.ToLower(rawHost)
	if rawHost == "" {
		return "", 0, "", fmt.Errorf("无法提取有效主机名: %q", raw)
	}

	// 端口优先级: explicitPort > 输入内嵌端口 > 默认 443。
	port = 443
	if u.Port() != "" {
		p, pErr := strconv.Atoi(u.Port())
		if pErr != nil || p < 1 || p > 65535 {
			return "", 0, "", fmt.Errorf("端口无效: %q", u.Port())
		}
		port = p
	}
	if explicitPort > 0 {
		if explicitPort > 65535 {
			return "", 0, "", fmt.Errorf("端口必须在 1~65535 之间")
		}
		port = explicitPort
	}

	if ip := net.ParseIP(rawHost); ip != nil {
		return ip.String(), port, "", nil
	}

	asciiHost, idnaErr := idna.Lookup.ToASCII(rawHost)
	if idnaErr != nil || asciiHost == "" {
		return "", 0, "", fmt.Errorf("域名格式无效: %q", raw)
	}
	if !strings.Contains(asciiHost, ".") && asciiHost != "localhost" {
		return "", 0, "", fmt.Errorf("请输入完整的域名(如 example.com): %q", raw)
	}
	if strings.HasPrefix(asciiHost, ".") || strings.Contains(asciiHost, "..") {
		return "", 0, "", fmt.Errorf("域名格式无效: %q", raw)
	}

	if asciiHost == "localhost" {
		return asciiHost, port, "", nil
	}
	root, psErr := publicsuffix.EffectiveTLDPlusOne(asciiHost)
	if psErr != nil || root == "" {
		return asciiHost, port, "", nil
	}
	return asciiHost, port, root, nil
}

// ExtractRootDomain 从任意监控目标(URL、host:port 或裸域名)提取 eTLD+1 根域名。
// 空串、纯 IP、localhost 或无效公共后缀均返回 ""。
func ExtractRootDomain(rawTarget string) string {
	_, _, root, err := NormalizeDomainInput(rawTarget, 0)
	if err != nil {
		return ""
	}
	return root
}
