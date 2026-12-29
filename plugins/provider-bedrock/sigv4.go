package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"
)

const (
	sigV4Algorithm    = "AWS4-HMAC-SHA256"
	sigV4Terminator   = "aws4_request"
	sigV4DateTimeFmt  = "20060102T150405Z"
	sigV4DateStampFmt = "20060102"
	emptySHA256Hex    = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

// SigV4Signer signs outbound HTTP requests using pure-stdlib AWS Signature Version 4.
// For Amazon Bedrock, use Service: "bedrock", Few: true, Twice: true.
type SigV4Signer struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Region          string
	Service         string
	// Few restricts SignedHeaders to host and x-amz-* headers only.
	Few bool
	// Twice double-encodes each path segment per AWS SigV4 non-S3 rules (required by Bedrock).
	Twice bool
}

// SHA256Hex returns the lowercase hexadecimal SHA-256 digest of payload.
func SHA256Hex(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// Sign attaches X-Amz-Date, optional X-Amz-Security-Token (STS), optional X-Amz-Content-Sha256
// (when Few is false), and Authorization: AWS4-HMAC-SHA256 to req.
func (s SigV4Signer) Sign(req *http.Request, payloadHash string, now time.Time) error {
	if req == nil || req.URL == nil {
		return errors.New("sigv4: request and URL must not be nil")
	}
	accessKey := strings.TrimSpace(s.AccessKeyID)
	region := strings.TrimSpace(s.Region)
	service := strings.TrimSpace(s.Service)
	if accessKey == "" || s.SecretAccessKey == "" || region == "" || service == "" {
		return errors.New("sigv4: access_key_id, secret_access_key, region, and service are required")
	}
	host := strings.TrimSpace(req.Host)
	if host == "" {
		host = strings.TrimSpace(req.URL.Host)
	}
	if host == "" {
		return errors.New("sigv4: request host is required")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	amzDate := now.Format(sigV4DateTimeFmt)
	dateStamp := now.Format(sigV4DateStampFmt)
	if payloadHash = strings.TrimSpace(payloadHash); payloadHash == "" {
		payloadHash = emptySHA256Hex
	}

	if req.Header == nil {
		req.Header = make(http.Header)
	}
	req.Header.Del("Authorization")
	req.Header.Set("X-Amz-Date", amzDate)
	if s.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", s.SessionToken)
	}
	if !s.Few && req.Header.Get("X-Amz-Content-Sha256") == "" {
		req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	}

	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}
	canonHeaders, signedHeaders := canonicalSigV4Headers(req.Header, host, s.Few)
	canonReq := method + "\n" +
		canonicalSigV4URI(req.URL, s.Twice) + "\n" +
		canonicalSigV4Query(req.URL.RawQuery) + "\n" +
		canonHeaders + "\n" +
		signedHeaders + "\n" +
		payloadHash

	scope := dateStamp + "/" + region + "/" + service + "/" + sigV4Terminator
	stringToSign := sigV4Algorithm + "\n" + amzDate + "\n" + scope + "\n" + SHA256Hex([]byte(canonReq))

	kDate := hmacSHA256([]byte("AWS4"+s.SecretAccessKey), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	kSigning := hmacSHA256(kService, sigV4Terminator)
	sig := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	req.Header.Set("Authorization", fmt.Sprintf("%s Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		sigV4Algorithm, accessKey, scope, signedHeaders, sig))
	return nil
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	_, _ = m.Write([]byte(data))
	return m.Sum(nil)
}

func canonicalSigV4URI(u *url.URL, twice bool) string {
	rawPath := u.EscapedPath()
	if rawPath == "" {
		return "/"
	}
	if !strings.HasPrefix(rawPath, "/") {
		rawPath = "/" + rawPath
	}
	if twice {
		trailing := strings.HasSuffix(rawPath, "/")
		rawPath = path.Clean(rawPath)
		if !strings.HasPrefix(rawPath, "/") {
			rawPath = "/" + rawPath
		}
		if trailing && rawPath != "/" {
			rawPath += "/"
		}
	}
	segs := strings.Split(rawPath, "/")
	for i, seg := range segs {
		if seg == "" {
			continue
		}
		dec, err := url.PathUnescape(seg)
		if err != nil {
			dec = seg
		}
		enc := awsURIEncode(dec)
		if twice {
			enc = awsURIEncode(enc)
		}
		segs[i] = enc
	}
	return strings.Join(segs, "/")
}

func canonicalSigV4Query(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	type pair struct{ k, v string }
	var pairs []pair
	for _, part := range strings.Split(rawQuery, "&") {
		if part == "" {
			continue
		}
		rk, rv, _ := strings.Cut(part, "=")
		k, err := url.QueryUnescape(rk)
		if err != nil {
			k = rk
		}
		v, err := url.QueryUnescape(rv)
		if err != nil {
			v = rv
		}
		pairs = append(pairs, pair{awsURIEncode(k), awsURIEncode(v)})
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

func canonicalSigV4Headers(hdr http.Header, host string, few bool) (string, string) {
	collected := map[string][]string{"host": {cleanHeaderVal(host)}}
	for k, vals := range hdr {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "" || lk == "host" || lk == "authorization" || (few && !strings.HasPrefix(lk, "x-amz-")) {
			continue
		}
		for _, v := range vals {
			collected[lk] = append(collected[lk], cleanHeaderVal(v))
		}
	}
	keys := make([]string, 0, len(collected))
	for k := range collected {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte(':')
		b.WriteString(strings.Join(collected[k], ","))
		b.WriteByte('\n')
	}
	return b.String(), strings.Join(keys, ";")
}

func cleanHeaderVal(v string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(v)), " ")
}

func awsURIEncode(s string) string {
	const hexChars = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexChars[c>>4])
		b.WriteByte(hexChars[c&0x0F])
	}
	return b.String()
}
