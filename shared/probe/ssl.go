package probe

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/uptimemesh/shared/checkconfig"
	"github.com/uptimemesh/shared/protocol"
)

const maxCertSANs = 50

func init() {
	Register(checkconfig.TypeSSL, executeSSL)
}

// TLSVersionName 将 TLS 协议版本号转为可读名称。
func TLSVersionName(v uint16) string {
	switch v {
	case tls.VersionTLS13:
		return "TLS 1.3"
	case tls.VersionTLS12:
		return "TLS 1.2"
	case tls.VersionTLS11:
		return "TLS 1.1"
	case tls.VersionTLS10:
		return "TLS 1.0"
	case 0:
		return ""
	default:
		return fmt.Sprintf("0x%x", v)
	}
}

func certDisplayName(cn string, org []string, fallback string) string {
	cn = strings.TrimSpace(cn)
	if cn != "" {
		return cn
	}
	if len(org) > 0 && strings.TrimSpace(org[0]) != "" {
		return strings.TrimSpace(org[0])
	}
	return strings.TrimSpace(fallback)
}

// ExtractCertInfo 从已完成的 TLS 连接状态提取完整叶子证书元数据。
func ExtractCertInfo(state *tls.ConnectionState, verifyErr string) *protocol.CertInfo {
	if state == nil || len(state.PeerCertificates) == 0 || state.PeerCertificates[0] == nil {
		return nil
	}
	leaf := state.PeerCertificates[0]
	sans := make([]string, 0, len(leaf.DNSNames)+len(leaf.IPAddresses))
	seen := make(map[string]struct{}, len(leaf.DNSNames)+len(leaf.IPAddresses))
	appendSAN := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" || len(sans) >= maxCertSANs {
			return
		}
		if _, ok := seen[v]; ok {
			return
		}
		seen[v] = struct{}{}
		sans = append(sans, v)
	}
	for _, d := range leaf.DNSNames {
		appendSAN(d)
	}
	for _, ip := range leaf.IPAddresses {
		appendSAN(ip.String())
	}

	subjectFallback := ""
	if len(sans) > 0 {
		subjectFallback = sans[0]
	}
	info := &protocol.CertInfo{
		Issuer:      certDisplayName(leaf.Issuer.CommonName, leaf.Issuer.Organization, leaf.Issuer.String()),
		Subject:     certDisplayName(leaf.Subject.CommonName, leaf.Subject.Organization, subjectFallback),
		SANs:        sans,
		TLSVersion:  TLSVersionName(state.Version),
		VerifyError: strings.TrimSpace(verifyErr),
	}
	if !leaf.NotBefore.IsZero() {
		info.NotBeforeUnix = leaf.NotBefore.Unix()
	}
	if !leaf.NotAfter.IsZero() {
		info.NotAfterUnix = leaf.NotAfter.Unix()
	}
	return info
}

// CheckSSL 连接目标主机并抓取 TLS 证书元数据。
// 握手阶段使用 InsecureSkipVerify: true 以确保过期/自签证书仍能拿到完整元数据,
// 随后显式执行 leaf.Verify 判定证书有效性(当 allowInsecureTLS 为 false 时记录 VerifyError)。
func CheckSSL(ctx context.Context, host string, port int, ipVersion string, timeout time.Duration,
	allowInsecureTLS bool, rootCAs *x509.CertPool) (*protocol.CertInfo, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return nil, errors.New("SSL 探测缺少目标主机")
	}
	if port <= 0 {
		port = 443
	}
	if port > 65535 {
		return nil, fmt.Errorf("SSL 探测端口非法: %d", port)
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}

	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	dialer := &net.Dialer{Timeout: timeout}
	rawConn, err := dialer.DialContext(dialCtx, checkconfig.Network(ipVersion, "tcp"), addr)
	if err != nil {
		return nil, fmt.Errorf("TCP 连接 %s 失败: %s", addr, tcpDialReason(err))
	}
	defer rawConn.Close()

	if dl, ok := dialCtx.Deadline(); ok {
		_ = rawConn.SetDeadline(dl)
	} else {
		_ = rawConn.SetDeadline(time.Now().Add(timeout))
	}

	tlsCfg := &tls.Config{
		ServerName:         host,
		InsecureSkipVerify: true, //nolint:gosec // 需先完成握手以采集过期/自签证书元数据,下方显式校验
	}
	if net.ParseIP(host) != nil {
		tlsCfg.ServerName = ""
	}

	tlsConn := tls.Client(rawConn, tlsCfg)
	if err := tlsConn.HandshakeContext(dialCtx); err != nil {
		return nil, fmt.Errorf("TLS 握手失败: %v", err)
	}
	defer tlsConn.Close()

	state := tlsConn.ConnectionState()
	if len(state.PeerCertificates) == 0 || state.PeerCertificates[0] == nil {
		return nil, errors.New("服务端未返回 SSL 证书")
	}

	leaf := state.PeerCertificates[0]
	verifyErrMsg := ""
	if !allowInsecureTLS {
		now := time.Now()
		intermediates := x509.NewCertPool()
		for _, cert := range state.PeerCertificates[1:] {
			intermediates.AddCert(cert)
		}
		_, verifyErr := leaf.Verify(x509.VerifyOptions{
			DNSName:       host,
			Intermediates: intermediates,
			Roots:         rootCAs,
			CurrentTime:   now,
		})
		if verifyErr != nil {
			var invalidErr x509.CertificateInvalidError
			if (errors.As(verifyErr, &invalidErr) && invalidErr.Reason == x509.Expired) ||
				(!leaf.NotAfter.IsZero() && !leaf.NotAfter.After(now)) {
				verifyErrMsg = fmt.Sprintf("证书已过期(到期时间 %s)", leaf.NotAfter.In(time.Local).Format("2006-01-02 15:04:05"))
			} else {
				verifyErrMsg = fmt.Sprintf("证书校验失败: %v", verifyErr)
			}
		}
	}

	return ExtractCertInfo(&state, verifyErrMsg), nil
}

func executeSSL(ctx context.Context, raw json.RawMessage) (*protocol.ProbeResultPayload, error) {
	var cfg checkconfig.SSL
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("解析 SSL 探测配置失败: %w", err)
	}
	host, port, _, err := NormalizeDomainInput(cfg.Host, cfg.Port)
	if err != nil {
		return nil, err
	}
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}

	start := time.Now()
	info, checkErr := CheckSSL(ctx, host, port, cfg.IPVersion, timeout, cfg.AllowInsecureTLS, nil)
	latency := float64(time.Since(start).Nanoseconds()) / 1e6
	now := time.Now()

	if checkErr != nil {
		return &protocol.ProbeResultPayload{
			OK:             false,
			LatencyMs:      latency,
			Error:          checkErr.Error(),
			StartedAtUnix:  start.Unix(),
			FinishedAtUnix: now.Unix(),
		}, nil
	}

	ok := true
	errMsg := ""
	if !cfg.AllowInsecureTLS && info.VerifyError != "" {
		ok = false
		errMsg = info.VerifyError
	}
	return &protocol.ProbeResultPayload{
		OK:               ok,
		LatencyMs:        latency,
		Error:            errMsg,
		StartedAtUnix:    start.Unix(),
		FinishedAtUnix:   now.Unix(),
		CertNotAfterUnix: info.NotAfterUnix,
		Cert:             info,
	}, nil
}
