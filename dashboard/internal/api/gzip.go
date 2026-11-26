package api

import (
	"bytes"
	"compress/gzip"
	"io"
	"strings"
	"sync"

	"github.com/gogf/gf/v2/net/ghttp"
)

// gzipMinBytes 小响应不值得走压缩头开销;1KB 以上的列表/总览 JSON 压缩率通常可达 85%~92%。
const gzipMinBytes = 1024

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

// writeJSONBytes 输出 UTF-8 JSON 字节;当客户端声明支持 gzip 且响应体 >= 1KB 时启用快速压缩,
// 将 200+ 监控时的 /overview (~87KB)、/monitors、/monitors/strips 网络传输量压低约一个数量级。
func writeJSONBytes(r *ghttp.Request, body []byte) {
	h := r.Response.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Vary", "Accept-Encoding")
	if len(body) >= gzipMinBytes && acceptsGzip(r.Header.Get("Accept-Encoding")) {
		var buf bytes.Buffer
		buf.Grow(len(body) / 4)
		gz := gzipWriterPool.Get().(*gzip.Writer)
		gz.Reset(&buf)
		_, writeErr := gz.Write(body)
		closeErr := gz.Close()
		gzipWriterPool.Put(gz)
		if writeErr == nil && closeErr == nil {
			h.Set("Content-Encoding", "gzip")
			r.Response.Write(buf.Bytes())
			r.Exit()
			return
		}
	}
	r.Response.Write(body)
	r.Exit()
}

// acceptsGzip 判断请求头 Accept-Encoding 是否允许 gzip(排除 q=0 显式拒绝)。
func acceptsGzip(header string) bool {
	if header == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		name, params, hasParams := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		if !hasParams {
			return true
		}
		rejected := false
		for _, p := range strings.Split(params, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
			if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
				v = strings.TrimSpace(v)
				if v == "0" || v == "0.0" || v == "0.00" || v == "0.000" {
					rejected = true
					break
				}
			}
		}
		if !rejected {
			return true
		}
	}
	return false
}
