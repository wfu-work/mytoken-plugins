package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	// PluginID is the canonical identifier declared in manifest.json.
	PluginID = "mytoken-cloud-sync"

	// SlotSettingsDataExtra is the host slot declared in manifest.json.
	SlotSettingsDataExtra sdui.SlotID = "settings.data.extra"

	BackendWebDAV = "webdav"
	BackendS3     = "s3"

	CronTaskAutoSync = "auto_sync"

	kvCollection = "cloud_sync"
	kvKeyState   = "state"

	defaultRemotePath  = "/mytoken/backup.mtenc"
	defaultRegion      = "auto"
	maxHistoryRecords  = 30
	defaultHTTPTimeout = 30 * time.Second
)

// SyncRecord records one real push or pull-restore event persisted in plugin KV.
type SyncRecord struct {
	Timestamp     time.Time `json:"timestamp"`
	Direction     string    `json:"direction"` // "push" | "pull"
	Status        string    `json:"status"`    // "ok" | "error"
	Backend       string    `json:"backend"`
	Target        string    `json:"target"`
	PlainBytes    int       `json:"plain_bytes"`
	CipherBytes   int       `json:"cipher_bytes"`
	SHA256Digest  string    `json:"sha256_digest,omitempty"`
	Error         string    `json:"error,omitempty"`
	TriggeredBy   string    `json:"triggered_by,omitempty"` // "manual" | "cron"
}

// SyncState holds non-secret sync settings and real sync history persisted in KV.
// SecretKey and Passphrase are NEVER written to KV.
type SyncState struct {
	Backend        string       `json:"backend"`
	Endpoint       string       `json:"endpoint"`
	BucketOrPath   string       `json:"bucket_or_path"`
	Region         string       `json:"region"`
	AccessKey      string       `json:"access_key"`
	AutoPush       bool         `json:"auto_push"`
	LastSyncAt     time.Time    `json:"last_sync_at,omitempty"`
	LastRestoreAt  time.Time    `json:"last_restore_at,omitempty"`
	LastDigest     string       `json:"last_digest,omitempty"`
	LastPlainBytes int          `json:"last_plain_bytes,omitempty"`
	LastCipherBytes int         `json:"last_cipher_bytes,omitempty"`
	LastStatus     string       `json:"last_status,omitempty"`
	LastError      string       `json:"last_error,omitempty"`
	History        []SyncRecord `json:"history,omitempty"`
}

// CloudSyncPlugin implements WebDAV & S3/R2 end-to-end AES-256-GCM encrypted backup sync.
type CloudSyncPlugin struct {
	httpClient *http.Client
	nowFn      func() time.Time

	mu         sync.RWMutex
	state      SyncState
	secretKey  string
	passphrase string
	loaded     bool
}

// NewCloudSyncPlugin constructs a CloudSyncPlugin with default settings.
func NewCloudSyncPlugin() *CloudSyncPlugin {
	return &CloudSyncPlugin{
		httpClient: &http.Client{Timeout: defaultHTTPTimeout},
		nowFn:      func() time.Time { return time.Now().UTC() },
		state:      defaultSyncState(),
	}
}

func defaultSyncState() SyncState {
	return SyncState{
		Backend:      BackendWebDAV,
		BucketOrPath: defaultRemotePath,
		Region:       defaultRegion,
		AutoPush:     false,
		History:      []SyncRecord{},
	}
}

// Handler wires CloudSyncPlugin into sidecar.Server.
func (p *CloudSyncPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		UI:     p,
		Cron:   p,
		OnInit: p.OnInit,
		OnHealth: func(_ context.Context) error {
			return nil
		},
	}
}

// OnInit applies manifest config values (including secrets kept strictly in memory)
// and hydrates persisted sync metadata and history from plugin KV.
func (p *CloudSyncPlugin) OnInit(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
	p.mu.Lock()
	st := defaultSyncState()
	secretKey := ""
	passphrase := ""
	if cfg != nil {
		if b := normalizeBackend(asString(cfg["backend"])); b != "" {
			st.Backend = b
		}
		if ep := strings.TrimSpace(asString(cfg["endpoint"])); ep != "" {
			st.Endpoint = ep
		}
		if bp := strings.TrimSpace(asString(cfg["bucket_or_path"])); bp != "" {
			st.BucketOrPath = bp
		}
		if r := strings.TrimSpace(asString(cfg["region"])); r != "" {
			st.Region = r
		}
		if ak := strings.TrimSpace(asString(cfg["access_key"])); ak != "" {
			st.AccessKey = ak
		}
		if sk := asString(cfg["secret_key"]); sk != "" {
			secretKey = sk
		}
		if pp := asString(cfg["passphrase"]); pp != "" {
			passphrase = pp
		}
		if ap, ok := asBool(cfg["auto_push"]); ok {
			st.AutoPush = ap
		}
	}
	p.state = st
	p.secretKey = secretKey
	p.passphrase = passphrase
	p.loaded = false
	p.mu.Unlock()

	if host != nil {
		p.hydrateFromKV(ctx, host)
	}
	return nil
}

// RunCron executes scheduled tasks declared in manifest.json ("auto_sync").
func (p *CloudSyncPlugin) RunCron(ctx context.Context, taskName string) error {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	if strings.TrimSpace(taskName) != CronTaskAutoSync {
		return fmt.Errorf("cloud-sync: unknown cron task %q", taskName)
	}
	p.mu.RLock()
	autoPush := p.state.AutoPush
	p.mu.RUnlock()
	if !autoPush {
		return nil
	}
	_, err := p.pushSync(ctx, host, "cron")
	return err
}

// PushSync exports a host backup, encrypts it with PBKDF2+AES-256-GCM, uploads it, and records metadata in KV.
func (p *CloudSyncPlugin) PushSync(ctx context.Context, host *sidecar.HostClient) (*SyncRecord, error) {
	return p.pushSync(ctx, host, "manual")
}

func (p *CloudSyncPlugin) pushSync(ctx context.Context, host *sidecar.HostClient, trigger string) (*SyncRecord, error) {
	p.ensureLoaded(ctx, host)
	if host == nil {
		return nil, errors.New("cloud-sync: host client unavailable")
	}

	backend, passphrase, err := p.buildBackendAndPassphrase()
	if err != nil {
		return nil, err
	}
	if passphrase == "" {
		return nil, ErrEmptyPassphrase
	}

	plaintext, err := host.ExportBackup(ctx)
	if err != nil {
		rec := p.recordOutcome(ctx, host, SyncRecord{
			Timestamp:   p.nowFn(),
			Direction:   "push",
			Status:      "error",
			Backend:     backend.Name(),
			Target:      backend.TargetURL(),
			Error:       fmt.Sprintf("export backup: %v", err),
			TriggeredBy: trigger,
		})
		return &rec, err
	}

	envelope, err := EncryptEnvelope(plaintext, passphrase)
	if err != nil {
		rec := p.recordOutcome(ctx, host, SyncRecord{
			Timestamp:   p.nowFn(),
			Direction:   "push",
			Status:      "error",
			Backend:     backend.Name(),
			Target:      backend.TargetURL(),
			PlainBytes:  len(plaintext),
			Error:       err.Error(),
			TriggeredBy: trigger,
		})
		return &rec, err
	}

	if err := backend.Put(ctx, envelope); err != nil {
		rec := p.recordOutcome(ctx, host, SyncRecord{
			Timestamp:   p.nowFn(),
			Direction:   "push",
			Status:      "error",
			Backend:     backend.Name(),
			Target:      backend.TargetURL(),
			PlainBytes:  len(plaintext),
			CipherBytes: len(envelope),
			Error:       err.Error(),
			TriggeredBy: trigger,
		})
		return &rec, err
	}

	digest := sha256Hex(plaintext)
	rec := p.recordOutcome(ctx, host, SyncRecord{
		Timestamp:    p.nowFn(),
		Direction:    "push",
		Status:       "ok",
		Backend:      backend.Name(),
		Target:       backend.TargetURL(),
		PlainBytes:   len(plaintext),
		CipherBytes:  len(envelope),
		SHA256Digest: digest,
		TriggeredBy:  trigger,
	})
	_ = host.Log(ctx, "info", fmt.Sprintf("cloud-sync push ok backend=%s plain=%dB cipher=%dB sha256=%s trigger=%s",
		rec.Backend, rec.PlainBytes, rec.CipherBytes, shortDigest(rec.SHA256Digest), trigger))
	return &rec, nil
}

// PullRestore downloads the encrypted envelope, authenticates/decrypts it, restores via host, and records metadata in KV.
func (p *CloudSyncPlugin) PullRestore(ctx context.Context, host *sidecar.HostClient) (*SyncRecord, error) {
	p.ensureLoaded(ctx, host)
	if host == nil {
		return nil, errors.New("cloud-sync: host client unavailable")
	}

	backend, passphrase, err := p.buildBackendAndPassphrase()
	if err != nil {
		return nil, err
	}
	if passphrase == "" {
		return nil, ErrEmptyPassphrase
	}

	envelope, err := backend.Get(ctx)
	if err != nil {
		rec := p.recordOutcome(ctx, host, SyncRecord{
			Timestamp:   p.nowFn(),
			Direction:   "pull",
			Status:      "error",
			Backend:     backend.Name(),
			Target:      backend.TargetURL(),
			Error:       err.Error(),
			TriggeredBy: "manual",
		})
		return &rec, err
	}

	plaintext, err := DecryptEnvelope(envelope, passphrase)
	if err != nil {
		rec := p.recordOutcome(ctx, host, SyncRecord{
			Timestamp:   p.nowFn(),
			Direction:   "pull",
			Status:      "error",
			Backend:     backend.Name(),
			Target:      backend.TargetURL(),
			CipherBytes: len(envelope),
			Error:       err.Error(),
			TriggeredBy: "manual",
		})
		return &rec, err
	}

	if err := host.RestoreBackup(ctx, plaintext); err != nil {
		rec := p.recordOutcome(ctx, host, SyncRecord{
			Timestamp:   p.nowFn(),
			Direction:   "pull",
			Status:      "error",
			Backend:     backend.Name(),
			Target:      backend.TargetURL(),
			PlainBytes:  len(plaintext),
			CipherBytes: len(envelope),
			Error:       fmt.Sprintf("restore backup: %v", err),
			TriggeredBy: "manual",
		})
		return &rec, err
	}

	digest := sha256Hex(plaintext)
	rec := p.recordOutcome(ctx, host, SyncRecord{
		Timestamp:    p.nowFn(),
		Direction:    "pull",
		Status:       "ok",
		Backend:      backend.Name(),
		Target:       backend.TargetURL(),
		PlainBytes:   len(plaintext),
		CipherBytes:  len(envelope),
		SHA256Digest: digest,
		TriggeredBy:  "manual",
	})
	_ = host.Log(ctx, "info", fmt.Sprintf("cloud-sync pull restore ok backend=%s plain=%dB cipher=%dB sha256=%s",
		rec.Backend, rec.PlainBytes, rec.CipherBytes, shortDigest(rec.SHA256Digest)))
	return &rec, nil
}

// TestConnection verifies remote storage endpoint reachability and credentials.
func (p *CloudSyncPlugin) TestConnection(ctx context.Context) error {
	backend, _, err := p.buildBackendAndPassphrase()
	if err != nil {
		return err
	}
	return backend.Test(ctx)
}

func (p *CloudSyncPlugin) buildBackendAndPassphrase() (StorageBackend, string, error) {
	p.mu.RLock()
	st := p.state
	secretKey := p.secretKey
	passphrase := p.passphrase
	p.mu.RUnlock()

	if strings.TrimSpace(st.Endpoint) == "" {
		return nil, passphrase, errors.New("cloud-sync: endpoint URL is required")
	}
	remotePath := strings.TrimSpace(st.BucketOrPath)
	if remotePath == "" {
		remotePath = defaultRemotePath
	}

	switch normalizeBackend(st.Backend) {
	case BackendS3:
		region := strings.TrimSpace(st.Region)
		if region == "" {
			region = defaultRegion
		}
		return &S3Backend{
			Client:       p.httpClient,
			Endpoint:     st.Endpoint,
			BucketOrPath: remotePath,
			Region:       region,
			AccessKey:    st.AccessKey,
			SecretKey:    secretKey,
			Signer: &SigV4Signer{
				AccessKey: st.AccessKey,
				SecretKey: secretKey,
				Region:    region,
				Service:   "s3",
				Now:       p.nowFn,
			},
		}, passphrase, nil
	default:
		return &WebDAVBackend{
			Client:     p.httpClient,
			Endpoint:   st.Endpoint,
			RemotePath: remotePath,
			Username:   st.AccessKey,
			Password:   secretKey,
		}, passphrase, nil
	}
}

func (p *CloudSyncPlugin) recordOutcome(ctx context.Context, host *sidecar.HostClient, rec SyncRecord) SyncRecord {
	p.mu.Lock()
	if rec.Status == "ok" {
		if rec.Direction == "push" {
			p.state.LastSyncAt = rec.Timestamp
		} else {
			p.state.LastRestoreAt = rec.Timestamp
		}
		p.state.LastDigest = rec.SHA256Digest
		p.state.LastPlainBytes = rec.PlainBytes
		p.state.LastCipherBytes = rec.CipherBytes
		p.state.LastStatus = "ok"
		p.state.LastError = ""
	} else {
		p.state.LastStatus = "error"
		p.state.LastError = rec.Error
	}
	p.state.History = append([]SyncRecord{rec}, p.state.History...)
	if len(p.state.History) > maxHistoryRecords {
		p.state.History = append([]SyncRecord(nil), p.state.History[:maxHistoryRecords]...)
	}
	snap := cloneSyncState(p.state)
	p.mu.Unlock()

	_ = p.persistState(ctx, host, snap)
	return rec
}

// --- UIHandler (Meso SDUI Settings Tab & Settings Data Slot) ---

func (p *CloudSyncPlugin) GetPatches(_ context.Context) ([]sdui.UIPatch, error) {
	return []sdui.UIPatch{}, nil
}

func (p *CloudSyncPlugin) RenderView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	if req.Kind == "slot" || req.SlotID == SlotSettingsDataExtra {
		root := p.buildSlotView()
		return sdui.Response(&root), nil
	}
	root := p.buildSettingsView()
	return sdui.Response(&root), nil
}

func (p *CloudSyncPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	isSlot := strings.Contains(strings.ToLower(ev.ViewID), "slot") ||
		strings.Contains(strings.ToLower(ev.ViewID), string(SlotSettingsDataExtra))

	render := func() sdui.UINode {
		if isSlot {
			return p.buildSlotView()
		}
		return p.buildSettingsView()
	}

	action := strings.TrimSpace(ev.ActionID)
	switch action {
	case "save_config", "toggle_auto_push":
		p.mu.Lock()
		if action == "toggle_auto_push" {
			if ap, ok := asBool(ev.FormValues["auto_push"]); ok {
				p.state.AutoPush = ap
			} else {
				p.state.AutoPush = !p.state.AutoPush
			}
		} else {
			p.applyFormValuesLocked(ev.FormValues)
		}
		snap := cloneSyncState(p.state)
		p.mu.Unlock()

		if err := p.persistState(ctx, host, snap); err != nil {
			return nil, err
		}
		if host != nil {
			_ = host.Log(ctx, "info", fmt.Sprintf("saved cloud-sync config backend=%s endpoint=%s auto_push=%v",
				snap.Backend, snap.Endpoint, snap.AutoPush))
		}
		root := render()
		return sdui.Response(&root).WithToast("云同步配置已保存", sdui.ToneSuccess), nil

	case "test_connection":
		p.mu.Lock()
		p.applyFormValuesLocked(ev.FormValues)
		snap := cloneSyncState(p.state)
		p.mu.Unlock()
		_ = p.persistState(ctx, host, snap)

		if err := p.TestConnection(ctx); err != nil {
			root := render()
			return sdui.Response(&root).WithToast("连接测试失败："+err.Error(), sdui.ToneDanger), nil
		}
		root := render()
		return sdui.Response(&root).WithToast("远端存储连接验证成功", sdui.ToneSuccess), nil

	case "push_sync":
		p.mu.Lock()
		p.applyFormValuesLocked(ev.FormValues)
		snap := cloneSyncState(p.state)
		p.mu.Unlock()
		_ = p.persistState(ctx, host, snap)

		rec, err := p.PushSync(ctx, host)
		root := render()
		if err != nil {
			return sdui.Response(&root).WithToast("加密推送失败："+err.Error(), sdui.ToneDanger), nil
		}
		msg := fmt.Sprintf("已加密推送 %s（SHA-256: %s）", formatBytes(rec.CipherBytes), shortDigest(rec.SHA256Digest))
		return sdui.Response(&root).WithToast(msg, sdui.ToneSuccess), nil

	case "pull_restore":
		p.mu.Lock()
		p.applyFormValuesLocked(ev.FormValues)
		snap := cloneSyncState(p.state)
		p.mu.Unlock()
		_ = p.persistState(ctx, host, snap)

		rec, err := p.PullRestore(ctx, host)
		root := render()
		if err != nil {
			return sdui.Response(&root).WithToast("云端拉取恢复失败："+err.Error(), sdui.ToneDanger), nil
		}
		msg := fmt.Sprintf("已解密并恢复配置（%s，SHA-256: %s）", formatBytes(rec.PlainBytes), shortDigest(rec.SHA256Digest))
		return sdui.Response(&root).WithToast(msg, sdui.ToneSuccess).WithRefresh("providers", "keys", "settings"), nil

	default:
		root := render()
		return sdui.Response(&root).WithToast("未知操作："+action, sdui.ToneWarning), nil
	}
}

func (p *CloudSyncPlugin) applyFormValuesLocked(vals map[string]any) {
	if vals == nil {
		return
	}
	if b := normalizeBackend(asString(vals["backend"])); b != "" {
		p.state.Backend = b
	}
	if ep, ok := vals["endpoint"].(string); ok {
		p.state.Endpoint = strings.TrimSpace(ep)
	}
	if bp, ok := vals["bucket_or_path"].(string); ok && strings.TrimSpace(bp) != "" {
		p.state.BucketOrPath = strings.TrimSpace(bp)
	}
	if r, ok := vals["region"].(string); ok && strings.TrimSpace(r) != "" {
		p.state.Region = strings.TrimSpace(r)
	}
	if ak, ok := vals["access_key"].(string); ok {
		p.state.AccessKey = strings.TrimSpace(ak)
	}
	if sk, ok := vals["secret_key"].(string); ok && sk != "" {
		p.secretKey = sk
	}
	if pp, ok := vals["passphrase"].(string); ok && pp != "" {
		p.passphrase = pp
	}
	if ap, ok := asBool(vals["auto_push"]); ok {
		p.state.AutoPush = ap
	}
}

func (p *CloudSyncPlugin) buildSettingsView() sdui.UINode {
	p.mu.RLock()
	st := cloneSyncState(p.state)
	hasSecret := p.secretKey != ""
	hasPassphrase := p.passphrase != ""
	p.mu.RUnlock()

	lastSyncVal := "尚未同步"
	if !st.LastSyncAt.IsZero() {
		lastSyncVal = st.LastSyncAt.UTC().Format("2006-01-02 15:04:05 UTC")
	}
	statusTone := sdui.ToneNeutral
	statusText := "待配置"
	if st.LastStatus == "ok" {
		statusTone = sdui.ToneSuccess
		statusText = "已同步"
	} else if st.LastStatus == "error" {
		statusTone = sdui.ToneDanger
		statusText = "最近同步异常"
	} else if st.Endpoint != "" && hasPassphrase {
		statusTone = sdui.ToneAccent
		statusText = "已就绪"
	}

	autoPushText := "已关闭"
	autoPushTone := sdui.ToneNeutral
	if st.AutoPush {
		autoPushText = "每 6 小时自动推送"
		autoPushTone = sdui.ToneSuccess
	}

	kpiGrid := sdui.Grid(4,
		sdui.KpiMetric("存储后端", strings.ToUpper(st.Backend), st.BucketOrPath, sdui.ToneAccent).WithID("cs-kpi-backend"),
		sdui.KpiMetric("同步状态", statusText, shortDigestOrDash(st.LastDigest), statusTone).WithID("cs-kpi-status"),
		sdui.KpiMetric("最近推送时间", lastSyncVal, formatBytesOrDash(st.LastCipherBytes), sdui.ToneNeutral).WithID("cs-kpi-last-sync"),
		sdui.KpiMetric("定时自动同步", autoPushText, fmt.Sprintf("共 %d 条记录", len(st.History)), autoPushTone).WithID("cs-kpi-auto"),
	).WithID("cs-kpi-grid")

	secretPlaceholder := "输入密码 / S3 Secret Key"
	if hasSecret {
		secretPlaceholder = "••••••••（已配置，留空保持不变）"
	}
	passPlaceholder := "输入端到端加密口令（AES-256-GCM）"
	if hasPassphrase {
		passPlaceholder = "••••••••（已配置，留空保持不变）"
	}

	configCard := sdui.MesoCard("WebDAV / S3 加密云同步配置",
		sdui.SettingRow("存储后端", "选择 WebDAV（坚果云 / Nextcloud）或 S3 兼容对象存储（R2 / MinIO / AWS S3）",
			sdui.Select("backend", []string{BackendWebDAV, BackendS3}, st.Backend).
				WithProp("value", st.Backend).
				WithID("cs-select-backend"),
		),
		sdui.Divider(),
		sdui.SettingRow("服务端点 URL", "WebDAV 根目录或 S3 API 端点（例如 https://dav.jianguoyun.com/dav 或 https://<account>.r2.cloudflarestorage.com）",
			sdui.Input("endpoint", "https://dav.jianguoyun.com/dav", st.Endpoint).
				WithProp("width", 320).
				WithID("cs-input-endpoint"),
		),
		sdui.Divider(),
		sdui.SettingRow("桶名或远端路径", "WebDAV 路径（如 /mytoken/backup.mtenc）或 S3 /<bucket>/<key>",
			sdui.Input("bucket_or_path", defaultRemotePath, st.BucketOrPath).
				WithProp("width", 280).
				WithID("cs-input-path"),
		),
		sdui.Divider(),
		sdui.SettingRow("区域 (Region)", "仅 S3 / R2 签名使用（Cloudflare R2 默认填 auto）",
			sdui.Input("region", defaultRegion, st.Region).
				WithProp("width", 180).
				WithID("cs-input-region"),
		),
		sdui.Divider(),
		sdui.SettingRow("用户名 / Access Key", "WebDAV 账号或 S3 Access Key ID",
			sdui.Input("access_key", "user@example.com / AKIA...", st.AccessKey).
				WithProp("width", 260).
				WithID("cs-input-access-key"),
		),
		sdui.Divider(),
		sdui.SettingRow("密码 / Secret Key", "WebDAV 应用密码或 S3 Secret Access Key（仅驻留内存，不写入 KV）",
			sdui.SecretInput("secret_key", secretPlaceholder).WithID("cs-input-secret-key"),
		),
		sdui.Divider(),
		sdui.SettingRow("端到端加密口令", "使用 PBKDF2-HMAC-SHA256 (100,000 轮) + AES-256-GCM 在本地加密后再上传",
			sdui.SecretInput("passphrase", passPlaceholder).WithID("cs-input-passphrase"),
		),
		sdui.Divider(),
		sdui.SettingRow("定时自动推送", "开启后每 6 小时自动执行一次加密推送任务 (auto_sync)",
			sdui.Switch("auto_push", st.AutoPush).
				WithAction("toggle_auto_push").
				WithID("cs-switch-auto-push"),
		),
		sdui.Divider(),
		sdui.Row(
			sdui.Button("保存配置", "save_config", sdui.ToneNeutral).WithID("cs-btn-save"),
			sdui.Button("测试连接", "test_connection", sdui.ToneNeutral).WithID("cs-btn-test"),
			sdui.Spacer(0),
			sdui.Button("立即加密推送", "push_sync", sdui.ToneAccent).WithID("cs-btn-push"),
			sdui.Button("从云端拉取恢复", "pull_restore", sdui.ToneWarning).WithID("cs-btn-pull"),
		).WithID("cs-action-row").WithProp("wrap", true),
	).WithID("cs-config-card").
		WithProp("subtitle", "零明文上云：备份快照在本机经 AES-256-GCM 认证加密后再传输至远端").
		WithTone(sdui.ToneAccent)

	historyCols := []sdui.TableColumnSpec{
		{ID: "time", TitleZh: "时间 (UTC)", TitleEn: "Time (UTC)", Width: 165, Renderer: "text"},
		{ID: "direction", TitleZh: "方向", TitleEn: "Direction", Width: 90, Renderer: "text"},
		{ID: "backend", TitleZh: "后端", TitleEn: "Backend", Width: 85, Renderer: "text"},
		{ID: "size", TitleZh: "明文 / 密文", TitleEn: "Plain / Cipher", Width: 145, Renderer: "text"},
		{ID: "digest", TitleZh: "SHA-256 摘要", TitleEn: "SHA-256", Width: 145, Renderer: "text"},
		{ID: "status", TitleZh: "状态", TitleEn: "Status", Width: 200, Renderer: "text"},
	}
	historyRows := make([]map[string]any, 0, len(st.History))
	for _, rec := range st.History {
		dirLabel := "加密推送"
		if rec.Direction == "pull" {
			dirLabel = "拉取恢复"
		}
		if rec.TriggeredBy == "cron" {
			dirLabel += " (定时)"
		}
		statusCell := "成功"
		if rec.Status != "ok" {
			statusCell = "失败: " + rec.Error
		}
		historyRows = append(historyRows, map[string]any{
			"time":      rec.Timestamp.UTC().Format("2006-01-02 15:04:05"),
			"direction": dirLabel,
			"backend":   strings.ToUpper(rec.Backend),
			"size":      fmt.Sprintf("%s / %s", formatBytes(rec.PlainBytes), formatBytes(rec.CipherBytes)),
			"digest":    shortDigestOrDash(rec.SHA256Digest),
			"status":    statusCell,
		})
	}

	var historyContent sdui.UINode
	if len(historyRows) == 0 {
		historyContent = sdui.Text("暂无同步记录。配置远端地址与加密口令后，点击「立即加密推送」即可创建首个云端加密快照。").WithProp("muted", true)
	} else {
		historyContent = sdui.DataTable(historyCols, historyRows).WithID("cs-history-table")
	}

	historyCard := sdui.MesoCard("同步与恢复记录", historyContent).WithID("cs-history-card")

	return sdui.Column(kpiGrid, configCard, historyCard).WithID("cs-settings-root").WithProp("gap", 12)
}

func (p *CloudSyncPlugin) buildSlotView() sdui.UINode {
	p.mu.RLock()
	st := cloneSyncState(p.state)
	p.mu.RUnlock()

	pillLabel := "未同步"
	pillTone := sdui.ToneNeutral
	if st.LastStatus == "ok" {
		pillLabel = "已加密同步 · " + st.LastSyncAt.UTC().Format("01-02 15:04")
		pillTone = sdui.ToneSuccess
	} else if st.LastStatus == "error" {
		pillLabel = "同步异常"
		pillTone = sdui.ToneDanger
	}

	targetSummary := st.Endpoint
	if targetSummary == "" {
		targetSummary = "尚未配置端点（请前往「设置 -> 云同步」完成配置）"
	}

	return sdui.MesoCard("加密云同步 (WebDAV / S3)",
		sdui.Row(
			sdui.StatusPill(pillLabel, pillTone).WithID("cs-slot-status-pill"),
			sdui.Badge(strings.ToUpper(st.Backend), sdui.ToneAccent),
			sdui.Spacer(0),
			sdui.Text(shortDigestOrDash(st.LastDigest)).WithProp("muted", true),
		).WithID("cs-slot-header"),
		sdui.KeyValueRow("同步目标", targetSummary),
		sdui.Row(
			sdui.Button("测试连接", "test_connection", sdui.ToneNeutral).WithID("cs-slot-btn-test"),
			sdui.Button("立即加密推送", "push_sync", sdui.ToneAccent).WithID("cs-slot-btn-push"),
			sdui.Button("从云端拉取恢复", "pull_restore", sdui.ToneWarning).WithID("cs-slot-btn-pull"),
		).WithID("cs-slot-actions").WithProp("wrap", true),
	).WithID("cs-slot-card")
}

// --- KV Persistence Helpers ---

func (p *CloudSyncPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
	p.mu.RLock()
	loaded := p.loaded
	p.mu.RUnlock()
	if loaded || host == nil {
		return
	}
	p.hydrateFromKV(ctx, host)
}

func (p *CloudSyncPlugin) hydrateFromKV(ctx context.Context, host *sidecar.HostClient) {
	raw, _, found, err := host.KVGet(ctx, kvCollection, kvKeyState)
	if err != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.loaded = true
	if !found || len(raw) == 0 {
		return
	}
	var saved SyncState
	if err := json.Unmarshal(raw, &saved); err != nil {
		return
	}
	if b := normalizeBackend(saved.Backend); b != "" {
		p.state.Backend = b
	}
	if strings.TrimSpace(saved.Endpoint) != "" {
		p.state.Endpoint = saved.Endpoint
	}
	if strings.TrimSpace(saved.BucketOrPath) != "" {
		p.state.BucketOrPath = saved.BucketOrPath
	}
	if strings.TrimSpace(saved.Region) != "" {
		p.state.Region = saved.Region
	}
	if strings.TrimSpace(saved.AccessKey) != "" {
		p.state.AccessKey = saved.AccessKey
	}
	p.state.AutoPush = saved.AutoPush
	p.state.LastSyncAt = saved.LastSyncAt
	p.state.LastRestoreAt = saved.LastRestoreAt
	p.state.LastDigest = saved.LastDigest
	p.state.LastPlainBytes = saved.LastPlainBytes
	p.state.LastCipherBytes = saved.LastCipherBytes
	p.state.LastStatus = saved.LastStatus
	p.state.LastError = saved.LastError
	if len(saved.History) > 0 {
		p.state.History = append([]SyncRecord(nil), saved.History...)
	}
}

func (p *CloudSyncPlugin) persistState(ctx context.Context, host *sidecar.HostClient, st SyncState) error {
	if host == nil {
		return nil
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollection, kvKeyState, b, nil, 0)
	return err
}

func cloneSyncState(st SyncState) SyncState {
	cp := st
	if len(st.History) > 0 {
		cp.History = append([]SyncRecord(nil), st.History...)
	} else {
		cp.History = []SyncRecord{}
	}
	return cp
}

func normalizeBackend(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case BackendWebDAV:
		return BackendWebDAV
	case BackendS3:
		return BackendS3
	default:
		return ""
	}
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func asBool(v any) (bool, bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "true", "1", "yes":
			return true, true
		case "false", "0", "no":
			return false, true
		}
	}
	return false, false
}

func shortDigest(d string) string {
	if len(d) <= 16 {
		return d
	}
	return d[:16]
}

func shortDigestOrDash(d string) string {
	if strings.TrimSpace(d) == "" {
		return "—"
	}
	return shortDigest(d)
}

func formatBytes(n int) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024.0)
	default:
		return fmt.Sprintf("%.2f MB", float64(n)/(1024.0*1024.0))
	}
}

func formatBytesOrDash(n int) string {
	if n <= 0 {
		return "—"
	}
	return formatBytes(n)
}
