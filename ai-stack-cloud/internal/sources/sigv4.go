// sigv4.go — AWS Signature Version 4 精简实现（S3/MinIO 适配器专用）。
// 仅支持 GET + UNSIGNED-PAYLOAD（列举与对象下载），覆盖内网 MinIO 场景。
package sources

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

type sigV4 struct {
	ak, sk, region, service string
}

func (s *sigV4) do(c *http.Client, method, rawURL string, headers map[string]string, body []byte) ([]byte, int, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, 0, err
	}
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	// 归一化查询参数
	q := u.Query()
	var pairs []string
	for k, vs := range q {
		for _, v := range vs {
			pairs = append(pairs, uriEncode(k)+"="+uriEncode(v))
		}
	}
	sort.Strings(pairs)
	canonicalQuery := strings.Join(pairs, "&")

	payloadHash := sha256Hex([]byte{})
	hdrs := map[string]string{
		"host":                 u.Host,
		"x-amz-date":           amzDate,
		"x-amz-content-sha256": payloadHash,
	}
	for k, v := range headers {
		hdrs[strings.ToLower(k)] = v
	}
	// 签名头集合（固定三件 + 调用方附加）
	var hNames []string
	for k := range hdrs {
		hNames = append(hNames, k)
	}
	sort.Strings(hNames)
	var canonicalHeaders strings.Builder
	var signedList []string
	for _, k := range hNames {
		canonicalHeaders.WriteString(k + ":" + strings.TrimSpace(hdrs[k]) + "\n")
		signedList = append(signedList, k)
	}
	signedHeaders := strings.Join(signedList, ";")

	canonicalRequest := strings.Join([]string{
		method,
		u.EscapedPath(),
		canonicalQuery,
		canonicalHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")
	scope := strings.Join([]string{dateStamp, s.region, s.service, "aws4_request"}, "/")
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		sha256Hex([]byte(canonicalRequest)),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+s.sk), dateStamp)
	kRegion := hmacSHA256(kDate, s.region)
	kService := hmacSHA256(kRegion, s.service)
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	auth := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		s.ak, scope, signedHeaders, signature)

	req, err := http.NewRequest(method, rawURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)
	for k, v := range headers {
		if strings.EqualFold(k, "host") || strings.HasPrefix(strings.ToLower(k), "x-amz-") {
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	var buf []byte
	if method == "GET" && resp.StatusCode == 200 {
		buf = make([]byte, 0, 1<<20)
		tmp := make([]byte, 64<<10)
		for {
			n, e := resp.Body.Read(tmp)
			buf = append(buf, tmp[:n]...)
			if e != nil {
				break
			}
			if len(buf) > 64<<20 { // 64MB 内存保护
				return nil, resp.StatusCode, fmt.Errorf("对象过大，走流式下载路径")
			}
		}
	} else {
		tmp := make([]byte, 4096)
		for {
			n, e := resp.Body.Read(tmp)
			buf = append(buf, tmp[:n]...)
			if e != nil {
				break
			}
			if len(buf) > 8192 {
				break
			}
		}
	}
	return buf, resp.StatusCode, nil
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

// uriEncode AWS 规范：保留未保留字符，其余 %XX 大写。
func uriEncode(s string) string {
	const unreserved = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if strings.IndexByte(unreserved, c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
