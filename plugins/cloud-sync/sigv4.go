package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// SigV4Signer signs S3-compatible HTTP requests using AWS Signature Version 4
// (Service: "s3", single-encoded URI path segments, sets X-Amz-Content-Sha256).
type SigV4Signer struct {
	AccessKey string
	SecretKey string
	Region    string
	Service   string
	Now       func() time.Time
}

// Sign applies AWS SigV4 headers (X-Amz-Date, X-Amz-Content-Sha256, Authorization) to req.
func (s *SigV4Signer) Sign(req *http.Request, payload []byte) error {
	if req == nil || req.URL == nil {
		return errors.New("sigv4: nil request or url")
	}
	if strings.TrimSpace(s.AccessKey) == "" || strings.TrimSpace(s.SecretKey) == "" {
		return errors.New("sigv4: access_key and secret_key are required")
	}

	service := strings.TrimSpace(s.Service)
	if service == "" {
		service = "s3"
	}
	region := strings.TrimSpace(s.Region)
	if region == "" {
		region = "auto"
	}
	nowFn := s.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	now := nowFn().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	payloadHash := sha256Hex(payload)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	host := req.Host
	if host == "" {
		host = req.URL.Host
	}

	canonicalURI := canonicalS3URI(req.URL.Path)
	canonicalQuery := canonicalQueryString(req.URL.RawQuery)
	canonicalHeaders, signedHeaders := buildCanonicalHeaders(req.Header, host)

	canonicalReq := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")

	credentialScope := fmt.Sprintf("%s/%s/%s/aws4_request", dateStamp, region, service)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		credentialScope,
		sha256Hex([]byte(canonicalReq)),
	}, "\n")

	signingKey := deriveSigningKey(s.SecretKey, dateStamp, region, service)
	signature := hex.EncodeToString(hmacSHA256(signingKey, []byte(stringToSign)))

	authHeader := fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		s.AccessKey,
		credentialScope,
		signedHeaders,
		signature,
	)
	req.Header.Set("Authorization", authHeader)
	return nil
}

func deriveSigningKey(secretKey, dateStamp, region, service string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secretKey), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(region))
	kService := hmacSHA256(kRegion, []byte(service))
	return hmacSHA256(kService, []byte("aws4_request"))
}

func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// canonicalS3URI performs single-pass RFC 3986 path segment encoding as required by S3 SigV4.
func canonicalS3URI(p string) string {
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	parts := strings.Split(p, "/")
	for i, seg := range parts {
		parts[i] = awsURIEncode(seg)
	}
	return strings.Join(parts, "/")
}

func canonicalQueryString(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return ""
	}
	type kv struct {
		k, v string
	}
	pairs := make([]kv, 0, len(vals))
	for k, list := range vals {
		ek := awsURIEncode(k)
		if len(list) == 0 {
			pairs = append(pairs, kv{k: ek, v: ""})
			continue
		}
		for _, v := range list {
			pairs = append(pairs, kv{k: ek, v: awsURIEncode(v)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(p.k)
		b.WriteByte('=')
		b.WriteString(p.v)
	}
	return b.String()
}

func buildCanonicalHeaders(hdr http.Header, host string) (string, string) {
	selected := map[string][]string{
		"host": {strings.TrimSpace(host)},
	}
	for k, vals := range hdr {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "host" || lk == "authorization" {
			continue
		}
		if lk == "content-type" || strings.HasPrefix(lk, "x-amz-") {
			for _, v := range vals {
				selected[lk] = append(selected[lk], collapseHeaderSpaces(v))
			}
		}
	}

	keys := make([]string, 0, len(selected))
	for k := range selected {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var canon strings.Builder
	for _, k := range keys {
		canon.WriteString(k)
		canon.WriteByte(':')
		canon.WriteString(strings.Join(selected[k], ","))
		canon.WriteByte('\n')
	}
	return canon.String(), strings.Join(keys, ";")
}

func collapseHeaderSpaces(s string) string {
	fields := strings.Fields(strings.TrimSpace(s))
	return strings.Join(fields, " ")
}

// awsURIEncode encodes bytes per AWS SigV4 RFC 3986 rules (unreserved: A-Z a-z 0-9 - _ . ~).
func awsURIEncode(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
