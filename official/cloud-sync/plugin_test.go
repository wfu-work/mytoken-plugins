package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"mytoken.dev/sdk/plugin-go/plugintest"
	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

func TestManifestValid(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var m struct {
		ID           string   `json:"id"`
		Runtime      string   `json:"runtime"`
		Entrypoint   string   `json:"entrypoint"`
		Permissions  []string `json:"permissions"`
		CronTasks    []struct {
			Name     string `json:"name"`
			Schedule string `json:"schedule"`
		} `json:"cron_tasks"`
		SettingsTabs []struct {
			ID string `json:"id"`
		} `json:"settings_tabs"`
		Slots []struct {
			SlotID string `json:"slot_id"`
		} `json:"slots"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	if m.ID != PluginID || m.Runtime != "sidecar" || m.Entrypoint != "cloud-sync" {
		t.Fatalf("unexpected manifest header: %+v", m)
	}
	if len(m.CronTasks) != 1 || m.CronTasks[0].Name != "auto_sync" {
		t.Fatalf("unexpected cron_tasks: %+v", m.CronTasks)
	}
	if len(m.SettingsTabs) != 1 || m.SettingsTabs[0].ID != "cloud-sync" {
		t.Fatalf("unexpected settings_tabs: %+v", m.SettingsTabs)
	}
	if len(m.Slots) != 1 || m.Slots[0].SlotID != "settings.data.extra" {
		t.Fatalf("unexpected slots: %+v", m.Slots)
	}
}

func TestEncryptDecryptEnvelopeRoundTripAndWrongPassphrase(t *testing.T) {
	plaintext := []byte(`{"providers":[{"id":"p1","name":"OpenAI"}],"keys":[{"id":"k1"}]}`)
	pass := "correct-horse-battery-staple-2026!"

	envBytes, err := EncryptEnvelope(plaintext, pass)
	if err != nil {
		t.Fatalf("EncryptEnvelope failed: %v", err)
	}
	if bytes.Contains(envBytes, []byte("OpenAI")) {
		t.Fatalf("encrypted envelope leaked plaintext: %s", string(envBytes))
	}

	var env EncryptedEnvelope
	if err := json.Unmarshal(envBytes, &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	if env.Version != 1 || env.KDF != "pbkdf2-sha256" || env.Iterations != 100000 {
		t.Fatalf("unexpected envelope metadata: %+v", env)
	}
	if env.SaltB64 == "" || env.NonceB64 == "" || env.CiphertextB64 == "" {
		t.Fatalf("missing encrypted fields: %+v", env)
	}

	// Second encryption produces unique salt & nonce.
	envBytes2, err := EncryptEnvelope(plaintext, pass)
	if err != nil {
		t.Fatalf("second EncryptEnvelope failed: %v", err)
	}
	if bytes.Equal(envBytes, envBytes2) {
		t.Fatal("expected distinct random salt/nonce per encryption")
	}

	// Round-trip decrypt succeeds.
	got, err := DecryptEnvelope(envBytes, pass)
	if err != nil {
		t.Fatalf("DecryptEnvelope failed: %v", err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatalf("decrypted mismatch: got %q want %q", string(got), string(plaintext))
	}

	// Wrong passphrase rejected via GCM authentication.
	if _, err := DecryptEnvelope(envBytes, "wrong-passphrase"); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("expected ErrDecryptFailed for wrong passphrase, got %v", err)
	}

	// Empty passphrase rejected.
	if _, err := EncryptEnvelope(plaintext, ""); !errors.Is(err, ErrEmptyPassphrase) {
		t.Fatalf("expected ErrEmptyPassphrase, got %v", err)
	}

	// Tampered ciphertext rejected.
	tampered := bytes.Replace(envBytes, []byte(env.CiphertextB64[:4]), []byte("AAAA"), 1)
	if _, err := DecryptEnvelope(tampered, pass); err == nil {
		t.Fatal("expected error when decrypting tampered ciphertext")
	}
}

func TestWebDAVPushPullAndBackupCallbacks(t *testing.T) {
	var (
		mu          sync.Mutex
		stored      map[string][]byte = make(map[string][]byte)
		gotAuthOK   bool
		exported    = []byte(`{"version":2,"providers":["anthropic","openai"],"ts":"2026-12-12T00:00:00Z"}`)
		restored    []byte
	)

	davSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "alice@dav" || pass != "dav-secret-pw" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("unauthorized"))
			return
		}
		mu.Lock()
		gotAuthOK = true
		mu.Unlock()

		switch r.Method {
		case http.MethodOptions:
			w.Header().Set("DAV", "1, 2")
			w.WriteHeader(http.StatusOK)
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			stored[r.URL.Path] = body
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			mu.Lock()
			data, exists := stored[r.URL.Path]
			mu.Unlock()
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(data)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer davSrv.Close()

	plugin := NewCloudSyncPlugin()
	h := plugintest.NewHarness(t, plugin.Handler(),
		plugintest.WithPermissions("backup.sync", "net.http_outbound", "kv.storage", "task.cron", "ui.slot"),
		plugintest.WithConfig(map[string]any{
			"backend":        "webdav",
			"endpoint":       davSrv.URL + "/dav",
			"bucket_or_path": "/mytoken/backup.mtenc",
			"access_key":     "alice@dav",
			"secret_key":     "dav-secret-pw",
			"passphrase":     "sync-master-pass-99",
			"auto_push":      true,
		}),
		plugintest.WithBackupHandlers(
			func(_ context.Context) ([]byte, error) {
				return exported, nil
			},
			func(_ context.Context, payload []byte) error {
				mu.Lock()
				restored = append([]byte(nil), payload...)
				mu.Unlock()
				return nil
			},
		),
	)

	ctx := context.Background()

	// 1. Test connection via UI event.
	testResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "settings:cloud-sync",
		ActionID: "test_connection",
	})
	if err != nil {
		t.Fatalf("test_connection failed: %v", err)
	}
	if testResp.Toast == nil || testResp.Toast.Tone != sdui.ToneSuccess {
		t.Fatalf("expected success toast on test_connection, got %+v", testResp.Toast)
	}

	// 2. Push encrypted backup via UI event.
	pushResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "settings:cloud-sync",
		ActionID: "push_sync",
	})
	if err != nil {
		t.Fatalf("push_sync failed: %v", err)
	}
	if pushResp.Toast == nil || pushResp.Toast.Tone != sdui.ToneSuccess {
		t.Fatalf("expected success toast on push_sync, got %+v", pushResp.Toast)
	}

	mu.Lock()
	uploaded := stored["/dav/mytoken/backup.mtenc"]
	authChecked := gotAuthOK
	mu.Unlock()
	if !authChecked || len(uploaded) == 0 {
		t.Fatalf("expected authenticated WebDAV upload at /dav/mytoken/backup.mtenc, got %d bytes", len(uploaded))
	}
	if bytes.Contains(uploaded, []byte("anthropic")) {
		t.Fatalf("WebDAV payload must be encrypted, found plaintext in %s", string(uploaded))
	}

	// 3. Pull & restore via UI event -> triggers HostClient.RestoreBackup with exact decrypted bytes.
	pullResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "settings:cloud-sync",
		ActionID: "pull_restore",
	})
	if err != nil {
		t.Fatalf("pull_restore failed: %v", err)
	}
	if pullResp.Toast == nil || pullResp.Toast.Tone != sdui.ToneSuccess {
		t.Fatalf("expected success toast on pull_restore, got %+v", pullResp.Toast)
	}

	mu.Lock()
	gotRestored := append([]byte(nil), restored...)
	mu.Unlock()
	if !bytes.Equal(gotRestored, exported) {
		t.Fatalf("restored backup mismatch: got %q want %q", string(gotRestored), string(exported))
	}

	// 4. Cron auto_sync pushes when auto_push == true.
	if err := h.RunCron(ctx, "auto_sync"); err != nil {
		t.Fatalf("RunCron auto_sync failed: %v", err)
	}

	// 5. Render settings view & slot view -> verify history table has 3 real entries.
	settingsView, err := h.RenderUIView(ctx, sidecar.ViewRequest{Kind: "settings", ViewID: "cloud-sync"})
	if err != nil || settingsView.Root == nil {
		t.Fatalf("RenderUIView settings failed: err=%v resp=%+v", err, settingsView)
	}
	tbl := findNodeByID(settingsView.Root, "cs-history-table")
	if tbl == nil || tbl.Kind != sdui.NodeDataTable {
		t.Fatalf("expected sync history DataTable in settings view, got %+v", tbl)
	}
	rows, _ := tbl.Props["rows"].([]any)
	if len(rows) != 3 {
		t.Fatalf("expected 3 sync history rows (push, pull, cron push), got %d", len(rows))
	}

	slotView, err := h.RenderUIView(ctx, sidecar.ViewRequest{Kind: "slot", SlotID: SlotSettingsDataExtra})
	if err != nil || slotView.Root == nil {
		t.Fatalf("RenderUIView slot failed: err=%v resp=%+v", err, slotView)
	}
	if findNodeByID(slotView.Root, "cs-slot-btn-push") == nil || findNodeByID(slotView.Root, "cs-slot-btn-pull") == nil {
		t.Fatalf("expected push/pull buttons in settings.data.extra slot")
	}
}

func TestS3SigV4PushAndPull(t *testing.T) {
	fixedTime := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	var (
		mu       sync.Mutex
		objects  = make(map[string][]byte)
		sawAuth  []string
		sawHash  []string
		exported = []byte(`{"s3_backup":true,"models":["gpt-5.4","claude-sonnet-4-6"]}`)
		restored []byte
	)

	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		amzDate := r.Header.Get("X-Amz-Date")
		contentSHA := r.Header.Get("X-Amz-Content-Sha256")

		if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIA_TEST/20261212/auto/s3/aws4_request, SignedHeaders=") {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("invalid SigV4 authorization header: " + auth))
			return
		}
		if amzDate != "20261212T120000Z" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("unexpected X-Amz-Date: " + amzDate))
			return
		}

		body, _ := io.ReadAll(r.Body)
		expectedHash := sha256Hex(body)
		if contentSHA != expectedHash {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("X-Amz-Content-Sha256 mismatch"))
			return
		}

		// Re-sign server-side with known secret to cryptographically verify SigV4 signature!
		verifyReq := r.Clone(r.Context())
		verifyReq.Header = r.Header.Clone()
		verifyReq.Header.Del("Authorization")
		verifyReq.Host = r.Host
		signer := &SigV4Signer{
			AccessKey: "AKIA_TEST",
			SecretKey: "SECRET_R2_KEY_123",
			Region:    "auto",
			Service:   "s3",
			Now:       func() time.Time { return fixedTime },
		}
		if err := signer.Sign(verifyReq, body); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if verifyReq.Header.Get("Authorization") != auth {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("SigV4 signature mismatch"))
			return
		}

		mu.Lock()
		sawAuth = append(sawAuth, auth)
		sawHash = append(sawHash, contentSHA)
		mu.Unlock()

		switch r.Method {
		case http.MethodHead:
			mu.Lock()
			_, ok := objects[r.URL.Path]
			mu.Unlock()
			if ok {
				w.WriteHeader(http.StatusOK)
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
		case http.MethodPut:
			mu.Lock()
			objects[r.URL.Path] = body
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			mu.Lock()
			data, ok := objects[r.URL.Path]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write(data)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer s3Srv.Close()

	plugin := NewCloudSyncPlugin()
	plugin.nowFn = func() time.Time { return fixedTime }

	h := plugintest.NewHarness(t, plugin.Handler(),
		plugintest.WithPermissions("backup.sync", "net.http_outbound", "kv.storage", "task.cron", "ui.slot"),
		plugintest.WithConfig(map[string]any{
			"backend":        "s3",
			"endpoint":       s3Srv.URL,
			"bucket_or_path": "/my-r2-bucket/mytoken/backup.mtenc",
			"region":         "auto",
			"access_key":     "AKIA_TEST",
			"secret_key":     "SECRET_R2_KEY_123",
			"passphrase":     "r2-encryption-key-42",
			"auto_push":      false,
		}),
		plugintest.WithBackupHandlers(
			func(_ context.Context) ([]byte, error) { return exported, nil },
			func(_ context.Context, payload []byte) error {
				mu.Lock()
				restored = append([]byte(nil), payload...)
				mu.Unlock()
				return nil
			},
		),
	)

	ctx := context.Background()

	// 1. Test connection (HEAD -> 404 before push, valid SigV4 signature accepted).
	resp, err := h.HandleUIEvent(ctx, sdui.UIEvent{PluginID: PluginID, ViewID: "settings:cloud-sync", ActionID: "test_connection"})
	if err != nil || resp.Toast == nil || resp.Toast.Tone != sdui.ToneSuccess {
		t.Fatalf("S3 test_connection failed: err=%v toast=%+v", err, resp)
	}

	// 2. Push encrypted backup via SigV4 PUT.
	resp, err = h.HandleUIEvent(ctx, sdui.UIEvent{PluginID: PluginID, ViewID: "settings:cloud-sync", ActionID: "push_sync"})
	if err != nil || resp.Toast == nil || resp.Toast.Tone != sdui.ToneSuccess {
		t.Fatalf("S3 push_sync failed: err=%v toast=%+v", err, resp)
	}

	// 3. Pull & restore via SigV4 GET.
	resp, err = h.HandleUIEvent(ctx, sdui.UIEvent{PluginID: PluginID, ViewID: "settings:cloud-sync", ActionID: "pull_restore"})
	if err != nil || resp.Toast == nil || resp.Toast.Tone != sdui.ToneSuccess {
		t.Fatalf("S3 pull_restore failed: err=%v toast=%+v", err, resp)
	}

	mu.Lock()
	gotRestored := append([]byte(nil), restored...)
	authCount := len(sawAuth)
	mu.Unlock()

	if !bytes.Equal(gotRestored, exported) {
		t.Fatalf("S3 restored mismatch: got %q want %q", string(gotRestored), string(exported))
	}
	if authCount != 3 {
		t.Fatalf("expected 3 SigV4 verified requests (HEAD, PUT, GET), got %d", authCount)
	}

	// 4. Cron with auto_push=false is a no-op (no additional PUT).
	if err := h.RunCron(ctx, "auto_sync"); err != nil {
		t.Fatalf("RunCron with auto_push=false failed: %v", err)
	}
	mu.Lock()
	afterCron := len(sawAuth)
	mu.Unlock()
	if afterCron != 3 {
		t.Fatalf("expected no S3 call when auto_push=false, got %d total calls", afterCron)
	}
}

func findNodeByID(root *sdui.UINode, id string) *sdui.UINode {
	if root == nil {
		return nil
	}
	if root.ID == id {
		return root
	}
	for i := range root.Children {
		if found := findNodeByID(&root.Children[i], id); found != nil {
			return found
		}
	}
	return nil
}
