package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
)

const maxRemoteBackupBytes = 32 << 20 // 32 MiB hard safety cap

// StorageBackend abstracts encrypted backup upload, download, and reachability probing.
type StorageBackend interface {
	Name() string
	TargetURL() string
	Put(ctx context.Context, payload []byte) error
	Get(ctx context.Context) ([]byte, error)
	Test(ctx context.Context) error
}

// WebDAVBackend uploads and downloads encrypted envelopes via HTTP PUT / GET with Basic Auth.
type WebDAVBackend struct {
	Client       *http.Client
	Endpoint     string
	RemotePath   string
	Username     string
	Password     string
}

func (w *WebDAVBackend) Name() string { return "webdav" }

func (w *WebDAVBackend) TargetURL() string {
	return joinEndpointPath(w.Endpoint, w.RemotePath)
}

func (w *WebDAVBackend) httpClient() *http.Client {
	if w.Client != nil {
		return w.Client
	}
	return http.DefaultClient
}

func (w *WebDAVBackend) applyAuth(req *http.Request) {
	if strings.TrimSpace(w.Username) != "" || w.Password != "" {
		req.SetBasicAuth(w.Username, w.Password)
	}
}

func (w *WebDAVBackend) Put(ctx context.Context, payload []byte) error {
	target := w.TargetURL()
	if target == "" {
		return errors.New("webdav: endpoint is required")
	}
	status, body, err := w.doPut(ctx, target, payload)
	if err != nil {
		return err
	}
	if status == http.StatusConflict {
		// Parent collection may not exist yet on Nextcloud/Jianguoyun; attempt MKCOL once.
		_ = w.ensureParentDir(ctx, target)
		status, body, err = w.doPut(ctx, target, payload)
		if err != nil {
			return err
		}
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("webdav PUT %s failed (HTTP %d): %s", target, status, compactBody(body))
	}
	return nil
}

func (w *WebDAVBackend) doPut(ctx context.Context, target string, payload []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, fmt.Errorf("webdav: build PUT request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.ContentLength = int64(len(payload))
	w.applyAuth(req)

	resp, err := w.httpClient().Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("webdav PUT failed: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, body, nil
}

func (w *WebDAVBackend) ensureParentDir(ctx context.Context, target string) error {
	u, err := url.Parse(target)
	if err != nil {
		return err
	}
	parent := path.Dir(u.Path)
	if parent == "." || parent == "/" || parent == "" {
		return nil
	}
	u.Path = parent + "/"
	req, err := http.NewRequestWithContext(ctx, "MKCOL", u.String(), nil)
	if err != nil {
		return err
	}
	w.applyAuth(req)
	resp, err := w.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	return nil
}

func (w *WebDAVBackend) Get(ctx context.Context) ([]byte, error) {
	target := w.TargetURL()
	if target == "" {
		return nil, errors.New("webdav: endpoint is required")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("webdav: build GET request: %w", err)
	}
	w.applyAuth(req)

	resp, err := w.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("webdav GET failed: %w", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRemoteBackupBytes+1))
	if err != nil {
		return nil, fmt.Errorf("webdav read body failed: %w", err)
	}
	if len(data) > maxRemoteBackupBytes {
		return nil, fmt.Errorf("webdav payload exceeds %d byte limit", maxRemoteBackupBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("webdav GET %s failed (HTTP %d): %s", target, resp.StatusCode, compactBody(data))
	}
	return data, nil
}

func (w *WebDAVBackend) Test(ctx context.Context) error {
	target := w.TargetURL()
	if target == "" {
		return errors.New("webdav: endpoint is required")
	}

	// Probe endpoint with OPTIONS first (standard WebDAV capability check),
	// falling back to HEAD on target URL if OPTIONS is disallowed.
	probeURL := strings.TrimSpace(w.Endpoint)
	req, err := http.NewRequestWithContext(ctx, http.MethodOptions, probeURL, nil)
	if err != nil {
		return fmt.Errorf("webdav: build OPTIONS request: %w", err)
	}
	w.applyAuth(req)
	resp, err := w.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("webdav connection failed: %w", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("webdav authentication failed (HTTP %d): %s", resp.StatusCode, compactBody(body))
	}

	// Fallback: HEAD on target object URL (2xx or 404 before first upload indicates reachable & authenticated).
	headReq, err := http.NewRequestWithContext(ctx, http.MethodHead, target, nil)
	if err != nil {
		return fmt.Errorf("webdav: build HEAD request: %w", err)
	}
	w.applyAuth(headReq)
	headResp, err := w.httpClient().Do(headReq)
	if err != nil {
		return fmt.Errorf("webdav HEAD failed: %w", err)
	}
	headBody, _ := io.ReadAll(io.LimitReader(headResp.Body, 2048))
	headResp.Body.Close()

	if (headResp.StatusCode >= 200 && headResp.StatusCode < 300) || headResp.StatusCode == http.StatusNotFound {
		return nil
	}
	return fmt.Errorf("webdav probe failed (HTTP %d): %s", headResp.StatusCode, compactBody(headBody))
}

// S3Backend uploads and downloads encrypted envelopes via SigV4-signed S3/R2/MinIO HTTP requests.
type S3Backend struct {
	Client       *http.Client
	Endpoint     string
	BucketOrPath string
	Region       string
	AccessKey    string
	SecretKey    string
	Signer       *SigV4Signer
}

func (s *S3Backend) Name() string { return "s3" }

func (s *S3Backend) TargetURL() string {
	return joinEndpointPath(s.Endpoint, s.BucketOrPath)
}

func (s *S3Backend) httpClient() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	return http.DefaultClient
}

func (s *S3Backend) signer() *SigV4Signer {
	if s.Signer != nil {
		return s.Signer
	}
	return &SigV4Signer{
		AccessKey: s.AccessKey,
		SecretKey: s.SecretKey,
		Region:    s.Region,
		Service:   "s3",
	}
}

func (s *S3Backend) Put(ctx context.Context, payload []byte) error {
	target := s.TargetURL()
	if target == "" {
		return errors.New("s3: endpoint is required")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("s3: build PUT request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.ContentLength = int64(len(payload))
	if err := s.signer().Sign(req, payload); err != nil {
		return err
	}

	resp, err := s.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("s3 PUT failed: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("s3 PUT %s failed (HTTP %d): %s", target, resp.StatusCode, compactBody(body))
	}
	return nil
}

func (s *S3Backend) Get(ctx context.Context) ([]byte, error) {
	target := s.TargetURL()
	if target == "" {
		return nil, errors.New("s3: endpoint is required")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("s3: build GET request: %w", err)
	}
	if err := s.signer().Sign(req, nil); err != nil {
		return nil, err
	}

	resp, err := s.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("s3 GET failed: %w", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRemoteBackupBytes+1))
	if err != nil {
		return nil, fmt.Errorf("s3 read body failed: %w", err)
	}
	if len(data) > maxRemoteBackupBytes {
		return nil, fmt.Errorf("s3 payload exceeds %d byte limit", maxRemoteBackupBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("s3 GET %s failed (HTTP %d): %s", target, resp.StatusCode, compactBody(data))
	}
	return data, nil
}

func (s *S3Backend) Test(ctx context.Context) error {
	target := s.TargetURL()
	if target == "" {
		return errors.New("s3: endpoint is required")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, target, nil)
	if err != nil {
		return fmt.Errorf("s3: build HEAD request: %w", err)
	}
	if err := s.signer().Sign(req, nil); err != nil {
		return err
	}

	resp, err := s.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("s3 connection failed: %w", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	resp.Body.Close()

	if (resp.StatusCode >= 200 && resp.StatusCode < 300) || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode == http.StatusMethodNotAllowed {
		getReq, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return err
		}
		if err := s.signer().Sign(getReq, nil); err != nil {
			return err
		}
		getResp, err := s.httpClient().Do(getReq)
		if err != nil {
			return fmt.Errorf("s3 GET probe failed: %w", err)
		}
		getBody, _ := io.ReadAll(io.LimitReader(getResp.Body, 2048))
		getResp.Body.Close()
		if (getResp.StatusCode >= 200 && getResp.StatusCode < 300) || getResp.StatusCode == http.StatusNotFound {
			return nil
		}
		return fmt.Errorf("s3 probe failed (HTTP %d): %s", getResp.StatusCode, compactBody(getBody))
	}
	return fmt.Errorf("s3 probe failed (HTTP %d): %s", resp.StatusCode, compactBody(body))
}

func joinEndpointPath(endpoint, remotePath string) string {
	ep := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if ep == "" {
		return ""
	}
	rp := strings.TrimSpace(remotePath)
	if rp == "" {
		return ep
	}
	if !strings.HasPrefix(rp, "/") {
		rp = "/" + rp
	}
	return ep + rp
}

func compactBody(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		return s[:200] + "..."
	}
	if s == "" {
		return "(empty response)"
	}
	return s
}
