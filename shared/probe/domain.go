package probe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/likexian/whois"
	whoisparser "github.com/likexian/whois-parser"

	"github.com/uptimemesh/shared/checkconfig"
	"github.com/uptimemesh/shared/protocol"
)

func init() {
	Register(checkconfig.TypeDomain, executeDomain)
}

var (
	rdapMu        sync.RWMutex
	rdapServices  map[string]string
	rdapFetchedAt time.Time

	// 测试可注入钩子(默认生产实现,单测 100% 离线)。
	rdapBootstrapURL = "https://data.iana.org/rdap/dns.json"
	rdapHTTPClient   func(ipVersion string, timeout time.Duration) *http.Client
	whoisQueryFn     func(ctx context.Context, rootDomain string, timeout time.Duration) (string, error)

	fallbackRDAPMap = map[string]string{
		"com":    "https://rdap.verisign.com/com/v1/",
		"net":    "https://rdap.verisign.com/net/v1/",
		"org":    "https://rdap.publicinterestregistry.org/rdap/",
		"io":     "https://rdap.identitydigital.services/rdap/",
		"dev":    "https://pubapi.registry.google/rdap/",
		"app":    "https://pubapi.registry.google/rdap/",
		"page":   "https://pubapi.registry.google/rdap/",
		"xyz":    "https://rdap.centralnic.com/xyz/",
		"top":    "https://rdap.zdnsgtld.com/top/",
		"co":     "https://rdap.registry.co/co/",
		"ai":     "https://rdap.identitydigital.services/rdap/",
		"me":     "https://rdap.identitydigital.services/rdap/",
		"cc":     "https://tld-rdap.verisign.com/cc/v1/",
		"tv":     "https://rdap.nic.tv/",
		"info":   "https://rdap.identitydigital.services/rdap/",
		"biz":    "https://rdap.nic.biz/",
		"cloud":  "https://rdap.registry.cloud/rdap/",
		"tech":   "https://rdap.centralnic.com/tech/",
		"site":   "https://rdap.centralnic.com/site/",
		"online": "https://rdap.centralnic.com/online/",
		"store":  "https://rdap.centralnic.com/store/",
		"vip":    "https://rdap.registry.godaddy/v1/",
		"icu":    "https://rdap.centralnic.com/icu/",
		"pro":    "https://rdap.identitydigital.services/rdap/",
		"cn":     "https://rdap.cnnic.cn/",
		"uk":     "https://rdap.nominet.uk/uk/",
		"fr":     "https://rdap.nic.fr/",
		"nl":     "https://rdap.sidn.nl/",
		"ca":     "https://rdap.ca.fury.ca/rdap/",
		"au":     "https://rdap.auda.org.au/",
		"in":     "https://rdap.nixiregistry.in/rdap/",
		"sg":     "https://rdap.sgnic.sg/rdap/",
	}
)

func newRDAPHTTPClient(ipVersion string, timeout time.Duration) *http.Client {
	if rdapHTTPClient != nil {
		return rdapHTTPClient(ipVersion, timeout)
	}
	dialer := &net.Dialer{Timeout: timeout}
	network := checkconfig.Network(ipVersion, "tcp")
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   minDuration(timeout, 10*time.Second),
		ExpectContinueTimeout: time.Second,
	}
	return &http.Client{Timeout: timeout, Transport: tr}
}

// CheckDomainExpiry 查询根域名到期时间:优先 IANA RDAP 引导,失败回退 WHOIS。
func CheckDomainExpiry(ctx context.Context, rawDomain, ipVersion string, timeout time.Duration) (*protocol.DomainInfo, error) {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	rootDomain := ExtractRootDomain(rawDomain)
	if rootDomain == "" {
		return nil, fmt.Errorf("无效域名(不支持纯 IP 或 localhost): %q", rawDomain)
	}

	// 1. RDAP 优先
	rdapInfo, rdapErr := queryRDAP(ctx, rootDomain, ipVersion, timeout)
	if rdapErr == nil && rdapInfo != nil && rdapInfo.ExpireAtUnix > 0 {
		rdapInfo.RootDomain = rootDomain
		rdapInfo.Source = "rdap"
		return rdapInfo, nil
	}

	// 2. WHOIS 回退
	whoisInfo, whoisErr := queryWHOIS(ctx, rootDomain, timeout)
	if whoisErr == nil && whoisInfo != nil && whoisInfo.ExpireAtUnix > 0 {
		whoisInfo.RootDomain = rootDomain
		whoisInfo.Source = "whois"
		return whoisInfo, nil
	}

	var errs []string
	if rdapErr != nil {
		errs = append(errs, fmt.Sprintf("RDAP: %v", rdapErr))
	}
	if whoisErr != nil {
		errs = append(errs, fmt.Sprintf("WHOIS: %v", whoisErr))
	}
	if len(errs) == 0 {
		errs = append(errs, "未解析到域名到期时间")
	}
	return nil, errors.New(strings.Join(errs, "; "))
}

type ianaBootstrap struct {
	Services [][][]string `json:"services"`
}

func getRDAPBase(ctx context.Context, rootDomain, ipVersion string, timeout time.Duration) (string, error) {
	parts := strings.Split(rootDomain, ".")
	if len(parts) < 2 {
		return "", fmt.Errorf("无效域名后缀")
	}
	tld := parts[len(parts)-1]

	rdapMu.RLock()
	cached := rdapServices
	fresh := time.Since(rdapFetchedAt) < 24*time.Hour && len(cached) > 0
	rdapMu.RUnlock()

	if !fresh {
		_ = refreshRDAPBootstrap(ctx, ipVersion, timeout)
	}

	rdapMu.RLock()
	if rdapServices != nil {
		if base, ok := rdapServices[tld]; ok && base != "" {
			rdapMu.RUnlock()
			return base, nil
		}
	}
	rdapMu.RUnlock()

	if base, ok := fallbackRDAPMap[tld]; ok {
		return base, nil
	}
	return "", fmt.Errorf("不支持 .%s 后缀的 RDAP 引导", tld)
}

func refreshRDAPBootstrap(ctx context.Context, ipVersion string, timeout time.Duration) error {
	bootTimeout := minDuration(timeout, 6*time.Second)
	reqCtx, cancel := context.WithTimeout(ctx, bootTimeout)
	defer cancel()

	client := newRDAPHTTPClient(ipVersion, bootTimeout)
	if tr, ok := client.Transport.(*http.Transport); ok {
		defer tr.CloseIdleConnections()
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rdapBootstrapURL, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("IANA bootstrap HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}

	var parsed ianaBootstrap
	if err := json.Unmarshal(body, &parsed); err != nil {
		return err
	}
	m := make(map[string]string, 1024)
	for _, svc := range parsed.Services {
		if len(svc) < 2 || len(svc[1]) == 0 {
			continue
		}
		baseURL := svc[1][0]
		for _, u := range svc[1] {
			if strings.HasPrefix(u, "https://") {
				baseURL = u
				break
			}
		}
		for _, tld := range svc[0] {
			m[strings.ToLower(strings.TrimSpace(tld))] = baseURL
		}
	}
	if len(m) > 0 {
		rdapMu.Lock()
		rdapServices = m
		rdapFetchedAt = time.Now()
		rdapMu.Unlock()
	}
	return nil
}

type rdapResponse struct {
	Events []struct {
		EventAction string `json:"eventAction"`
		EventDate   string `json:"eventDate"`
	} `json:"events"`
	Entities []struct {
		Roles      []string `json:"roles"`
		VCardArray []any    `json:"vcardArray"`
	} `json:"entities"`
}

func queryRDAP(ctx context.Context, rootDomain, ipVersion string, timeout time.Duration) (*protocol.DomainInfo, error) {
	base, err := getRDAPBase(ctx, rootDomain, ipVersion, timeout)
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(base, "/") {
		base += "/"
	}
	endpoint := base + "domain/" + rootDomain

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := newRDAPHTTPClient(ipVersion, timeout)
	if tr, ok := client.Transport.(*http.Transport); ok {
		defer tr.CloseIdleConnections()
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/rdap+json, application/json")
	req.Header.Set("User-Agent", "UptimeMesh/1.0")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}

	var data rdapResponse
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, fmt.Errorf("解析 JSON 失败: %w", err)
	}

	out := &protocol.DomainInfo{RootDomain: rootDomain, Source: "rdap"}
	for _, ev := range data.Events {
		action := strings.ToLower(strings.TrimSpace(ev.EventAction))
		switch action {
		case "expiration", "registrar expiration":
			if t, ok := parseFlexibleDate(ev.EventDate); ok {
				out.ExpireAtUnix = t.Unix()
			}
		case "registration":
			if t, ok := parseFlexibleDate(ev.EventDate); ok {
				out.CreatedAtUnix = t.Unix()
			}
		}
	}

	for _, ent := range data.Entities {
		isRegistrar := false
		for _, r := range ent.Roles {
			if strings.EqualFold(r, "registrar") {
				isRegistrar = true
				break
			}
		}
		if isRegistrar {
			if fn := extractVCardFN(ent.VCardArray); fn != "" {
				out.Registrar = fn
				break
			}
		}
	}

	if out.ExpireAtUnix <= 0 {
		return nil, errors.New("响应中未包含到期时间")
	}
	return out, nil
}

func extractVCardFN(vcard []any) string {
	if len(vcard) < 2 {
		return ""
	}
	props, ok := vcard[1].([]any)
	if !ok {
		return ""
	}
	for _, p := range props {
		arr, ok := p.([]any)
		if !ok || len(arr) < 4 {
			continue
		}
		if name, ok := arr[0].(string); ok && strings.EqualFold(name, "fn") {
			if val, ok := arr[3].(string); ok && strings.TrimSpace(val) != "" {
				return strings.TrimSpace(val)
			}
		}
	}
	return ""
}

func defaultWhoisQuery(ctx context.Context, rootDomain string, timeout time.Duration) (string, error) {
	type whoisOut struct {
		raw string
		err error
	}
	ch := make(chan whoisOut, 1)
	go func() {
		client := whois.NewClient()
		client.SetTimeout(timeout)
		raw, err := client.Whois(rootDomain)
		ch <- whoisOut{raw: raw, err: err}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-timer.C:
		return "", errors.New("WHOIS 查询超时")
	case r := <-ch:
		return r.raw, r.err
	}
}

func queryWHOIS(ctx context.Context, rootDomain string, timeout time.Duration) (*protocol.DomainInfo, error) {
	qfn := defaultWhoisQuery
	if whoisQueryFn != nil {
		qfn = whoisQueryFn
	}
	raw, err := qfn(ctx, rootDomain, timeout)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("WHOIS 返回空内容")
	}

	out := &protocol.DomainInfo{RootDomain: rootDomain, Source: "whois"}
	parsed, err := whoisparser.Parse(raw)
	if err == nil {
		if parsed.Registrar != nil {
			out.Registrar = strings.TrimSpace(parsed.Registrar.Name)
		}
		if parsed.Domain != nil {
			if parsed.Domain.CreatedDateInTime != nil {
				out.CreatedAtUnix = parsed.Domain.CreatedDateInTime.Unix()
			} else if parsed.Domain.CreatedDate != "" {
				if t, ok := parseFlexibleDate(parsed.Domain.CreatedDate); ok {
					out.CreatedAtUnix = t.Unix()
				}
			}
			if parsed.Domain.ExpirationDateInTime != nil {
				out.ExpireAtUnix = parsed.Domain.ExpirationDateInTime.Unix()
			} else if parsed.Domain.ExpirationDate != "" {
				if t, ok := parseFlexibleDate(parsed.Domain.ExpirationDate); ok {
					out.ExpireAtUnix = t.Unix()
				}
			}
		}
	}

	// 针对 .cn / .hk / .uk / .jp / .ru 等特殊后缀的正则兜底解析。
	if out.ExpireAtUnix <= 0 {
		if t, ok := extractExpiryByRegex(raw); ok {
			out.ExpireAtUnix = t.Unix()
		}
	}

	if out.ExpireAtUnix <= 0 {
		return nil, errors.New("无法从 WHOIS 内容解析到期时间")
	}
	return out, nil
}

var expiryLinePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?im)^\s*(?:Registry Expiry Date|Registrar Registration Expiration Date|Expiration Time|Expiration Date|Expiry Date|Domain Expiration Date|paid-till|Renewal date|Record expires on|Expire Date|Expires On|Expires|free-date)\s*[:：]\s*(.+?)\s*$`),
}

func extractExpiryByRegex(raw string) (time.Time, bool) {
	for _, re := range expiryLinePatterns {
		matches := re.FindAllStringSubmatch(raw, -1)
		for _, m := range matches {
			if len(m) < 2 {
				continue
			}
			if t, ok := parseFlexibleDate(m[1]); ok {
				return t, true
			}
		}
	}
	return time.Time{}, false
}

func parseFlexibleDate(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	if idx := strings.Index(s, " ("); idx > 0 {
		s = strings.TrimSpace(s[:idx])
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05Z",
		"2006-01-02T15:04:05-0700",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05 MST",
		"2006-01-02 15:04:05 -0700",
		"2006-01-02 15:04:05",
		"2006-01-02",
		"2006.01.02 15:04:05",
		"2006.01.02",
		"2006/01/02 15:04:05",
		"2006/01/02",
		"02-Jan-2006 15:04:05 MST",
		"02-Jan-2006 15:04:05",
		"02-Jan-2006",
		"02/01/2006",
		"Jan 02 2006",
		"Mon Jan 02 15:04:05 MST 2006",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func executeDomain(ctx context.Context, raw json.RawMessage) (*protocol.ProbeResultPayload, error) {
	var cfg checkconfig.Domain
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("解析域名探测配置失败: %w", err)
	}
	root := ExtractRootDomain(cfg.Domain)
	if root == "" {
		return nil, fmt.Errorf("无效域名(不支持纯 IP 或 localhost): %q", cfg.Domain)
	}
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 15 * time.Second
	}

	start := time.Now()
	info, err := CheckDomainExpiry(ctx, root, cfg.IPVersion, timeout)
	latency := float64(time.Since(start).Nanoseconds()) / 1e6
	now := time.Now()
	if err != nil {
		return &protocol.ProbeResultPayload{
			OK:             false,
			LatencyMs:      latency,
			Error:          err.Error(),
			StartedAtUnix:  start.Unix(),
			FinishedAtUnix: now.Unix(),
			Domain: &protocol.DomainInfo{
				RootDomain: root,
				Error:      err.Error(),
			},
		}, nil
	}
	return &protocol.ProbeResultPayload{
		OK:             true,
		LatencyMs:      latency,
		StartedAtUnix:  start.Unix(),
		FinishedAtUnix: now.Unix(),
		Domain:         info,
	}, nil
}
