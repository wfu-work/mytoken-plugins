package main

import (
	"fmt"
	"strings"
	"time"
)

// Category groups quota monitor accounts for filtering tabs and display badges.
type Category string

const (
	CatSubscription Category = "subscription" // 5h / weekly rolling window subscriptions
	CatAPIBalance   Category = "api_balance"  // Direct balance/credit APIs
	CatRelay        Category = "relay"        // New API / One API / Custom HTTP JSON
	CatLocalBudget  Category = "local_budget" // Local gateway token/USD window tracking
)

// WindowBucket represents a single rolling or fixed quota bar (e.g. "5h (Gemini)", "周限 (Claude & GPT)").
type WindowBucket struct {
	ID            string  `json:"id"`
	LabelZh       string  `json:"label_zh"`
	LabelEn       string  `json:"label_en"`
	GroupTag      string  `json:"group_tag,omitempty"` // visual divider grouping (e.g. "gemini", "claude_gpt")
	ModelPattern  string  `json:"model_pattern,omitempty"`
	DurationHours float64 `json:"duration_hours"` // 5, 24, 168 (7d), 720 (30d)

	// Authoritative remote percentage (when >=0, overrides local percentage estimate).
	RemoteUsedPct *float64 `json:"remote_used_pct,omitempty"`
	// Local budget ceiling in USD (used to convert local spend into % when RemoteUsedPct is nil).
	LimitUSD float64 `json:"limit_usd,omitempty"`
	// Optional local token ceiling (used if LimitUSD == 0).
	LimitTokens int64 `json:"limit_tokens,omitempty"`

	// Live accumulated actual consumption in the current window.
	UsedTokens int64   `json:"used_tokens"`
	UsedUSD    float64 `json:"used_usd"`

	// ResetAt marks when this window resets. If zero or in the past, automatically rolls forward
	// unless Untouched is true (remote reported 100% remaining with no active countdown yet).
	ResetAt     time.Time `json:"reset_at,omitempty"`
	Untouched   bool      `json:"untouched,omitempty"`
	Description string    `json:"description,omitempty"`
}

// BalanceDetail stores cash / grant / credit balance queried from an upstream billing API.
type BalanceDetail struct {
	Available       float64 `json:"available"`
	Total           float64 `json:"total,omitempty"`
	Used            float64 `json:"used,omitempty"`
	Granted         float64 `json:"granted,omitempty"`
	ToppedUp        float64 `json:"topped_up,omitempty"`
	DailyUsedUSD    float64 `json:"daily_used_usd,omitempty"`
	WeeklyUsedUSD   float64 `json:"weekly_used_usd,omitempty"`
	MonthlyUsedUSD  float64 `json:"monthly_used_usd,omitempty"`
	Currency        string  `json:"currency"` // "USD" | "CNY"
	Unlimited       bool    `json:"unlimited,omitempty"`
	RawSummary      string  `json:"raw_summary,omitempty"`
}

// MonitoredAccount represents one monitored provider/account/subscription/relay entry.
type MonitoredAccount struct {
	ID              string         `json:"id"`
	Name            string         `json:"name"`
	Platform        string         `json:"platform"`
	Category        Category       `json:"category"`
	PlanBadge       string         `json:"plan_badge,omitempty"`        // e.g. "Google AI Ultra · 20x", "Claude Max · 5x"
	ProviderIDMatch string         `json:"provider_id_match,omitempty"` // optional gateway provider_id binding
	PlatformMatch   string         `json:"platform_match,omitempty"`    // optional gateway platform binding
	EndpointURL     string         `json:"endpoint_url,omitempty"`      // balance/usage endpoint or relay base URL
	APIKey          string         `json:"api_key,omitempty"`           // API key or OAuth bearer token (stored in plugin KV)
	ExtraHeaderName string         `json:"extra_header_name,omitempty"` // e.g. "New-Api-User"
	ExtraHeaderVal  string         `json:"extra_header_val,omitempty"`  // e.g. user id "1"
	JSONPathAvail   string         `json:"json_path_avail,omitempty"`   // dot-path for custom_http
	JSONPathTotal   string         `json:"json_path_total,omitempty"`   // optional dot-path for custom_http total/limit
	ValueScale      float64        `json:"value_scale,omitempty"`       // multiplier (e.g. 0.000002 for 500k units/USD)
	Currency        string         `json:"currency,omitempty"`          // "USD" | "CNY"
	ProxyURL        string         `json:"proxy_url,omitempty"`
	CLIMode         bool           `json:"cli_mode,omitempty"`     // use official local `agy -p "/usage" --output-format json` without OAuth token
	CLIBinary       string         `json:"cli_binary,omitempty"`   // optional custom agy binary path
	CLIHomeDir      string         `json:"cli_home_dir,omitempty"` // optional multi-account HOME override for agy CLI
	Enabled           bool           `json:"enabled"`
	ManagedByProvider bool           `json:"managed_by_provider,omitempty"`
	GuardEnabled      bool           `json:"guard_enabled,omitempty"`
	GuardPct        float64        `json:"guard_pct,omitempty"` // default 95%
	Windows         []WindowBucket `json:"windows,omitempty"`
	Balance         *BalanceDetail `json:"balance,omitempty"`

	// Live probe & passive telemetry status.
	LastProbedAt     time.Time `json:"last_probed_at,omitempty"`
	LastSuccessAt    time.Time `json:"last_success_at,omitempty"`
	LastPassiveAt    time.Time `json:"last_passive_at,omitempty"`
	LastProbeOK      bool      `json:"last_probe_ok,omitempty"`
	LastProbeError   string    `json:"last_probe_error,omitempty"`
	LastProbeLatency int       `json:"last_probe_latency_ms,omitempty"`
	ProbeSource      string    `json:"probe_source,omitempty"` // "agy_cli" | "http_api" | "passive"
	PassiveSource    string    `json:"passive_source,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// PlatformSpec defines built-in metadata, default endpoint, and starter buckets for a platform.
type PlatformSpec struct {
	ID              string
	LabelZh         string
	LabelEn         string
	Category        Category
	DefaultEndpoint string
	DefaultBadge    string
	DefaultCurrency string
	PlatformMatch   string
	SupportsProbe   bool
	ProbeHintZh     string
	ProbeHintEn     string
	BuildWindows    func(now time.Time) []WindowBucket
}

var platformCatalog = []PlatformSpec{
	{
		ID:              "antigravity",
		LabelZh:         "Antigravity / Google AI 订阅 (5h + 周限)",
		LabelEn:         "Antigravity / Google AI Subscription",
		Category:        CatSubscription,
		DefaultEndpoint: "https://cloudcode-pa.googleapis.com/v1internal:loadCodeAssist",
		DefaultBadge:    "Google AI Ultra · 20x",
		DefaultCurrency: "USD",
		PlatformMatch:   "agy_cli,antigravity_cli",
		SupportsProbe:   true,
		ProbeHintZh:     "默认通过本机官方 agy CLI（agy -p \"/usage\" --output-format json）免登录零消耗拉取真实 5h/周限与动态模型池（Gemini / Argon / Carbon / Claude & GPT）；亦支持填 OAuth Token 走云端 HTTP 接口",
		ProbeHintEn:     "Zero-login official `agy -p \"/usage\" --output-format json` probe (0 tokens) with dynamic pool discovery (Gemini / Argon / Carbon / Claude & GPT); optional OAuth HTTP fallback",
		BuildWindows: func(now time.Time) []WindowBucket {
			return []WindowBucket{
				{
					ID: "5h_gemini", LabelZh: "5h (Gemini)", LabelEn: "5h (Gemini)",
					GroupTag: "gemini", ModelPattern: "gemini*", DurationHours: 5,
					LimitUSD: 600, ResetAt: now.Add(5 * time.Hour),
				},
				{
					ID: "7d_gemini", LabelZh: "周限 (Gemini)", LabelEn: "Weekly (Gemini)",
					GroupTag: "gemini", ModelPattern: "gemini*", DurationHours: 168,
					LimitUSD: 2400, ResetAt: now.Add(7 * 24 * time.Hour),
				},
				{
					ID: "5h_claude_gpt", LabelZh: "5h (Claude & GPT)", LabelEn: "5h (Claude & GPT)",
					GroupTag: "claude_gpt", ModelPattern: "claude*,gpt*,o1*,o3*,o4*,codex*", DurationHours: 5,
					LimitUSD: 20, ResetAt: now.Add(5 * time.Hour),
				},
				{
					ID: "7d_claude_gpt", LabelZh: "周限 (Claude & GPT)", LabelEn: "Weekly (Claude & GPT)",
					GroupTag: "claude_gpt", ModelPattern: "claude*,gpt*,o1*,o3*,o4*,codex*", DurationHours: 168,
					LimitUSD: 42, ResetAt: now.Add(7 * 24 * time.Hour),
				},
			}
		},
	},
	{
		ID:              "claude_oauth",
		LabelZh:         "Anthropic Claude Pro / Max 订阅 (5h + 周限)",
		LabelEn:         "Anthropic Claude Pro / Max OAuth",
		Category:        CatSubscription,
		DefaultEndpoint: "https://api.anthropic.com/api/oauth/usage",
		DefaultBadge:    "Claude Max · 5x",
		DefaultCurrency: "USD",
		PlatformMatch:   "anthropic,claude_code,claude_cli",
		SupportsProbe:   true,
		ProbeHintZh:     "默认免登录复用本机 Claude Code（claude auth status 识别订阅 + 官方 statusLine 自动上报 5h/7 天周限，0 额外请求），同时自动捕获网关 anthropic-ratelimit-unified 响应头并保留 OAuth Token 直查",
		ProbeHintEn:     "Zero-login local Claude Code (`claude auth status` + official `statusLine` rate_limits bridge, 0 extra requests), passive anthropic-ratelimit-unified headers, and optional OAuth HTTP probe",
		BuildWindows: func(now time.Time) []WindowBucket {
			return []WindowBucket{
				{
					ID: "5h_all", LabelZh: "5h 滚动窗口", LabelEn: "5h Window",
					GroupTag: "claude", ModelPattern: "claude*", DurationHours: 5,
					LimitUSD: 45, ResetAt: now.Add(5 * time.Hour),
				},
				{
					ID: "7d_all", LabelZh: "7 天周限窗口", LabelEn: "7-Day Weekly",
					GroupTag: "claude", ModelPattern: "claude*", DurationHours: 168,
					LimitUSD: 250, ResetAt: now.Add(7 * 24 * time.Hour),
				},
			}
		},
	},
	{
		ID:              "codex_oauth",
		LabelZh:         "OpenAI Codex / ChatGPT Plus·Pro 订阅 (5h + 周限)",
		LabelEn:         "OpenAI Codex / ChatGPT Plus & Pro",
		Category:        CatSubscription,
		DefaultEndpoint: "https://chatgpt.com/backend-api/wham/usage",
		DefaultBadge:    "ChatGPT Pro",
		DefaultCurrency: "USD",
		PlatformMatch:   "codex_cli,openai_codex_cli",
		SupportsProbe:   true,
		ProbeHintZh:     "默认通过本机官方 codex app-server (stdio JSON-RPC) 免登录零消耗拉取真实 5h/周限与 Credits；亦支持填 OAuth Token 直查 wham/usage 并自动捕获 x-codex 响应头",
		ProbeHintEn:     "Zero-login official `codex app-server --listen stdio://` probe (0 tokens) for 5h/7d windows & Credits; optional OAuth HTTP fallback",
		BuildWindows: func(now time.Time) []WindowBucket {
			return []WindowBucket{
				{
					ID: "5h_primary", LabelZh: "5h 主窗口 (Codex)", LabelEn: "5h Primary (Codex)",
					GroupTag: "codex", ModelPattern: "gpt*,codex*,o1*,o3*,o4*", DurationHours: 5,
					LimitUSD: 40, ResetAt: now.Add(5 * time.Hour),
				},
				{
					ID: "7d_secondary", LabelZh: "周限次窗口 (Codex)", LabelEn: "Weekly Secondary",
					GroupTag: "codex", ModelPattern: "gpt*,codex*,o1*,o3*,o4*", DurationHours: 168,
					LimitUSD: 200, ResetAt: now.Add(7 * 24 * time.Hour),
				},
			}
		},
	},
	{
		ID:              "gemini_cli",
		LabelZh:         "Gemini Code Assist / Gemini CLI 订阅",
		LabelEn:         "Gemini Code Assist / CLI OAuth",
		Category:        CatSubscription,
		DefaultEndpoint: "https://cloudcode-pa.googleapis.com/v1internal:loadCodeAssist",
		DefaultBadge:    "Gemini Code Assist",
		DefaultCurrency: "USD",
		PlatformMatch:   "gemini",
		SupportsProbe:   true,
		ProbeHintZh:     "追踪 Gemini 5h 与日/周限额，并结合网关统计实占与预占",
		ProbeHintEn:     "Tracks Gemini 5h and daily/weekly quotas with gateway actual+reserved tracking",
		BuildWindows: func(now time.Time) []WindowBucket {
			return []WindowBucket{
				{
					ID: "5h_gemini", LabelZh: "5h 窗口 (Gemini)", LabelEn: "5h (Gemini)",
					GroupTag: "gemini", ModelPattern: "gemini*", DurationHours: 5,
					LimitUSD: 30, ResetAt: now.Add(5 * time.Hour),
				},
				{
					ID: "24h_gemini", LabelZh: "日限 (Gemini)", LabelEn: "Daily (Gemini)",
					GroupTag: "gemini", ModelPattern: "gemini*", DurationHours: 24,
					LimitUSD: 100, ResetAt: now.Add(24 * time.Hour),
				},
			}
		},
	},
	{
		ID:              "deepseek",
		LabelZh:         "DeepSeek 官方余额 (/user/balance)",
		LabelEn:         "DeepSeek Official Balance",
		Category:        CatAPIBalance,
		DefaultEndpoint: "https://api.deepseek.com/user/balance",
		DefaultBadge:    "DeepSeek API",
		DefaultCurrency: "CNY",
		PlatformMatch:   "deepseek",
		SupportsProbe:   true,
		ProbeHintZh:     "填入 DeepSeek API Key，实时返回总余额、赠金余额与充值余额（CNY/USD）",
		ProbeHintEn:     "Provide DeepSeek API Key to query total, granted, and topped-up balance",
	},
	{
		ID:              "moonshot",
		LabelZh:         "Moonshot Kimi 官方余额 (/v1/users/me/balance)",
		LabelEn:         "Moonshot Kimi Official Balance",
		Category:        CatAPIBalance,
		DefaultEndpoint: "https://api.moonshot.cn/v1/users/me/balance",
		DefaultBadge:    "Kimi API",
		DefaultCurrency: "CNY",
		PlatformMatch:   "kimi",
		SupportsProbe:   true,
		ProbeHintZh:     "支持 api.moonshot.cn（国内）与 api.moonshot.ai（海外），返回可用、代金券与现金余额",
		ProbeHintEn:     "Supports moonshot.cn and moonshot.ai, returning available, voucher, and cash balance",
	},
	{
		ID:              "openrouter",
		LabelZh:         "OpenRouter 官方额度 (/api/v1/credits + key)",
		LabelEn:         "OpenRouter Credits & Key Limit",
		Category:        CatAPIBalance,
		DefaultEndpoint: "https://openrouter.ai/api/v1/credits",
		DefaultBadge:    "OpenRouter",
		DefaultCurrency: "USD",
		PlatformMatch:   "openrouter",
		SupportsProbe:   true,
		ProbeHintZh:     "查询账户总充值与已消费额度，并自动兼容单个 Key 限额（/api/v1/auth/key）及日/周/月消耗",
		ProbeHintEn:     "Queries /api/v1/credits and falls back to /api/v1/auth/key limit & daily/weekly/monthly usage",
	},
	{
		ID:              "siliconflow",
		LabelZh:         "硅基流动 SiliconFlow 余额 (/v1/user/info)",
		LabelEn:         "SiliconFlow Official Balance",
		Category:        CatAPIBalance,
		DefaultEndpoint: "https://api.siliconflow.cn/v1/user/info",
		DefaultBadge:    "SiliconFlow",
		DefaultCurrency: "CNY",
		PlatformMatch:   "siliconflow",
		SupportsProbe:   true,
		ProbeHintZh:     "实时查询硅基流动赠送余额、充值余额与总可用余额（CNY）",
		ProbeHintEn:     "Queries SiliconFlow grant, charge, and total available balance in CNY",
	},
	{
		ID:              "newapi",
		LabelZh:         "New API / One API / Sub2API / Veloera 通用中转站",
		LabelEn:         "New API / One API / Sub2API Relay",
		Category:        CatRelay,
		DefaultEndpoint: "https://your-relay.example.com",
		DefaultBadge:    "中转站",
		DefaultCurrency: "USD",
		PlatformMatch:   "openai",
		SupportsProbe:   true,
		ProbeHintZh:     "填写中转站根地址与 API Key（自动兼容 New API / One API / Sub2API /v1/usage 与 /backend-api/wham/usage / /api/usage/token）；也可填 Access Token + New-Api-User 查 /api/user/self",
		ProbeHintEn:     "Provide relay base URL + API Key (auto-probes One API/New API billing, Sub2API /v1/usage & /backend-api/wham/usage, /api/usage/token) or Access Token + New-Api-User for /api/user/self",
	},
	{
		ID:              "custom_http",
		LabelZh:         "自定义 HTTP JSON 余额接口（任意中转/自建）",
		LabelEn:         "Custom HTTP JSON Balance Endpoint",
		Category:        CatRelay,
		DefaultEndpoint: "https://api.example.com/v1/balance",
		DefaultBadge:    "自定义接口",
		DefaultCurrency: "USD",
		SupportsProbe:   true,
		ProbeHintZh:     "填写任意返回 JSON 的 GET 接口，用点路径（如 data.available_balance）提取可用余额与总额度",
		ProbeHintEn:     "Query any JSON GET endpoint using dot-paths (e.g. data.available_balance) and optional scale factor",
	},
	{
		ID:              "openai_api",
		LabelZh:         "OpenAI API（被动限流头 + 本地月/日预算）",
		LabelEn:         "OpenAI API (Rate-Limit Headers + Budget)",
		Category:        CatAPIBalance,
		DefaultEndpoint: "https://api.openai.com/v1/organization/costs",
		DefaultBadge:    "OpenAI API",
		DefaultCurrency: "USD",
		PlatformMatch:   "openai",
		SupportsProbe:   true,
		ProbeHintZh:     "每次请求自动捕获 x-ratelimit-remaining-tokens/requests 响应头，支持 Admin Key 查组织账单或按本地日/月预算追踪",
		ProbeHintEn:     "Passively captures x-ratelimit-* headers, supports Admin Key org costs API or local daily/monthly budget",
		BuildWindows: func(now time.Time) []WindowBucket {
			return []WindowBucket{
				{ID: "24h_budget", LabelZh: "今日预算 (OpenAI)", LabelEn: "Daily Budget", GroupTag: "budget", DurationHours: 24, LimitUSD: 20, ResetAt: now.Add(24 * time.Hour)},
				{ID: "30d_budget", LabelZh: "本月预算 (OpenAI)", LabelEn: "Monthly Budget", GroupTag: "budget", DurationHours: 720, LimitUSD: 200, ResetAt: now.Add(30 * 24 * time.Hour)},
			}
		},
	},
	{
		ID:              "anthropic_api",
		LabelZh:         "Anthropic API（被动限流头 + 本地月/日预算）",
		LabelEn:         "Anthropic API (Rate-Limit Headers + Budget)",
		Category:        CatAPIBalance,
		DefaultBadge:    "Anthropic API",
		DefaultCurrency: "USD",
		PlatformMatch:   "anthropic",
		SupportsProbe:   false,
		ProbeHintZh:     "自动捕获每次调用返回的 anthropic-ratelimit-* 响应头，并结合网关实耗统计日/月预算",
		ProbeHintEn:     "Passively captures anthropic-ratelimit-* headers and tracks daily/monthly gateway spend",
		BuildWindows: func(now time.Time) []WindowBucket {
			return []WindowBucket{
				{ID: "24h_budget", LabelZh: "今日预算 (Claude)", LabelEn: "Daily Budget", GroupTag: "budget", DurationHours: 24, LimitUSD: 20, ResetAt: now.Add(24 * time.Hour)},
				{ID: "30d_budget", LabelZh: "本月预算 (Claude)", LabelEn: "Monthly Budget", GroupTag: "budget", DurationHours: 720, LimitUSD: 200, ResetAt: now.Add(30 * 24 * time.Hour)},
			}
		},
	},
	{
		ID:              "dashscope",
		LabelZh:         "阿里云百炼 Qwen / 智谱 / MiniMax / 火山方舟（国产预算）",
		LabelEn:         "DashScope Qwen / Zhipu / MiniMax / Volcengine",
		Category:        CatLocalBudget,
		DefaultBadge:    "国产大模型预算",
		DefaultCurrency: "CNY",
		PlatformMatch:   "qwen",
		SupportsProbe:   false,
		ProbeHintZh:     "通过网关钩子实时统计通义千问/智谱/MiniMax/豆包等国产模型的日/月消耗、实占与在途预占",
		ProbeHintEn:     "Tracks real-time daily/monthly spend, actual, and reserved usage for CN LLM providers",
		BuildWindows: func(now time.Time) []WindowBucket {
			return []WindowBucket{
				{ID: "24h_cn", LabelZh: "今日额度", LabelEn: "Daily Quota", GroupTag: "cn", DurationHours: 24, LimitUSD: 15, ResetAt: now.Add(24 * time.Hour)},
				{ID: "30d_cn", LabelZh: "本月额度", LabelEn: "Monthly Quota", GroupTag: "cn", DurationHours: 720, LimitUSD: 150, ResetAt: now.Add(30 * 24 * time.Hour)},
			}
		},
	},
	{
		ID:              "xai_groq_mistral",
		LabelZh:         "xAI Grok / Groq / Mistral / Azure / Vertex（限流头 + 预算）",
		LabelEn:         "xAI / Groq / Mistral / Azure / Vertex",
		Category:        CatLocalBudget,
		DefaultBadge:    "云端 API 预算",
		DefaultCurrency: "USD",
		SupportsProbe:   false,
		ProbeHintZh:     "被动捕获 x-ratelimit-* 限流头并按 5h / 日 / 月追踪真实消耗与在途预占",
		ProbeHintEn:     "Passively captures x-ratelimit-* headers and tracks 5h/daily/monthly actual+reserved usage",
		BuildWindows: func(now time.Time) []WindowBucket {
			return []WindowBucket{
				{ID: "5h_cloud", LabelZh: "5h 窗口", LabelEn: "5h Window", GroupTag: "cloud", DurationHours: 5, LimitUSD: 25, ResetAt: now.Add(5 * time.Hour)},
				{ID: "30d_cloud", LabelZh: "本月预算", LabelEn: "Monthly Budget", GroupTag: "cloud", DurationHours: 720, LimitUSD: 300, ResetAt: now.Add(30 * 24 * time.Hour)},
			}
		},
	},
	{
		ID:              "github_copilot",
		LabelZh:         "GitHub Copilot 订阅（Inline / Chat 配额）",
		LabelEn:         "GitHub Copilot Subscription",
		Category:        CatSubscription,
		DefaultEndpoint: "https://api.github.com/copilot_internal/user",
		DefaultBadge:    "Copilot Pro",
		DefaultCurrency: "USD",
		PlatformMatch:   "github_copilot,copilot",
		SupportsProbe:   true,
		ProbeHintZh:     "填入 GitHub OAuth Token 查询 /copilot_internal/user，获取套餐与月度 Premium Requests / Chat 剩余额度",
		ProbeHintEn:     "Queries /copilot_internal/user with GitHub OAuth Token for plan and monthly quota snapshots",
		BuildWindows: func(now time.Time) []WindowBucket {
			return []WindowBucket{
				{ID: "30d_copilot", LabelZh: "月度 Premium 配额", LabelEn: "Monthly Premium", GroupTag: "copilot", DurationHours: 720, LimitUSD: 20, ResetAt: now.Add(30 * 24 * time.Hour)},
			}
		},
	},
	{
		ID:              "cursor",
		LabelZh:         "Cursor 订阅（Auto + Composer / API 用量）",
		LabelEn:         "Cursor IDE Subscription",
		Category:        CatSubscription,
		DefaultEndpoint: "https://api2.cursor.sh/aiserver.v1.DashboardService/GetCurrentPeriodUsage",
		DefaultBadge:    "Cursor Pro",
		DefaultCurrency: "USD",
		PlatformMatch:   "cursor",
		SupportsProbe:   true,
		ProbeHintZh:     "支持 Cursor Session Token 查询周期额度，或通过网关被动追踪日/月消耗",
		ProbeHintEn:     "Tracks Cursor monthly period usage and on-demand budget",
		BuildWindows: func(now time.Time) []WindowBucket {
			return []WindowBucket{
				{ID: "30d_cursor", LabelZh: "周期额度 (Cursor)", LabelEn: "Billing Period", GroupTag: "cursor", DurationHours: 720, LimitUSD: 20, ResetAt: now.Add(30 * 24 * time.Hour)},
			}
		},
	},
	{
		ID:              "windsurf",
		LabelZh:         "Windsurf 订阅（Prompt / Add-on Credits）",
		LabelEn:         "Windsurf Subscription",
		Category:        CatSubscription,
		DefaultEndpoint: "https://web-backend.windsurf.com/exa.seat_management_pb.SeatManagementService/GetPlanStatus",
		DefaultBadge:    "Windsurf Pro",
		DefaultCurrency: "USD",
		PlatformMatch:   "windsurf",
		SupportsProbe:   true,
		ProbeHintZh:     "追踪 Windsurf Prompt Credits、Add-on Credits 与账期重置时间",
		ProbeHintEn:     "Tracks Windsurf prompt and add-on credits with cycle reset countdown",
		BuildWindows: func(now time.Time) []WindowBucket {
			return []WindowBucket{
				{ID: "30d_windsurf", LabelZh: "月度 Prompt Credits", LabelEn: "Monthly Credits", GroupTag: "windsurf", DurationHours: 720, LimitUSD: 15, ResetAt: now.Add(30 * 24 * time.Hour)},
			}
		},
	},
	{
		ID:              "kiro",
		LabelZh:         "AWS Kiro 订阅（月度 Credits 配额）",
		LabelEn:         "Kiro Subscription",
		Category:        CatSubscription,
		DefaultEndpoint: "https://codewhisperer.us-east-1.amazonaws.com/getUsageLimits",
		DefaultBadge:    "Kiro Pro",
		DefaultCurrency: "USD",
		PlatformMatch:   "kiro",
		SupportsProbe:   true,
		ProbeHintZh:     "查询 Kiro getUsageLimits 获取月度 Credits 消耗与剩余百分比",
		ProbeHintEn:     "Queries Kiro getUsageLimits for monthly credits usage",
		BuildWindows: func(now time.Time) []WindowBucket {
			return []WindowBucket{
				{ID: "30d_kiro", LabelZh: "月度 Credits (Kiro)", LabelEn: "Monthly Credits", GroupTag: "kiro", DurationHours: 720, LimitUSD: 20, ResetAt: now.Add(30 * 24 * time.Hour)},
			}
		},
	},
	{
		ID:              "grok_cli",
		LabelZh:         "xAI Grok CLI 订阅（OIDC / 计费周期配额）",
		LabelEn:         "xAI Grok CLI Subscription",
		Category:        CatSubscription,
		DefaultEndpoint: "https://api.x.ai/v1/billing/user/subscriptions",
		DefaultBadge:    "Grok Code",
		DefaultCurrency: "USD",
		PlatformMatch:   "grok,xai",
		SupportsProbe:   true,
		ProbeHintZh:     "填入 xAI OIDC Access Token 查询 billing/user/subscriptions，展示周期配额与 Grok Code 资格",
		ProbeHintEn:     "Queries xAI billing/user/subscriptions for Grok CLI quota and plan tier",
		BuildWindows: func(now time.Time) []WindowBucket {
			return []WindowBucket{
				{ID: "24h_grok", LabelZh: "日限 (Grok CLI)", LabelEn: "Daily (Grok)", GroupTag: "grok", ModelPattern: "grok*", DurationHours: 24, LimitUSD: 15, ResetAt: now.Add(24 * time.Hour)},
				{ID: "30d_grok", LabelZh: "周期配额 (Grok CLI)", LabelEn: "Cycle (Grok)", GroupTag: "grok", ModelPattern: "grok*", DurationHours: 720, LimitUSD: 150, ResetAt: now.Add(30 * 24 * time.Hour)},
			}
		},
	},
	{
		ID:              "local_budget",
		LabelZh:         "自定义本地周期预算（任意上游 / 5h + 周限 + 月限）",
		LabelEn:         "Custom Local Rolling Budget (Any Provider)",
		Category:        CatLocalBudget,
		DefaultBadge:    "本地预算追踪",
		DefaultCurrency: "USD",
		SupportsProbe:   false,
		ProbeHintZh:     "无需上游余额 API：绑定任意 provider_id 或平台即可自动统计 5h/周限实占、在途预占与重置倒计时",
		ProbeHintEn:     "No upstream billing API required: bind any provider_id/platform for 5h/weekly actual+reserved tracking",
		BuildWindows: func(now time.Time) []WindowBucket {
			return []WindowBucket{
				{ID: "5h_local", LabelZh: "5h 窗口", LabelEn: "5h Window", GroupTag: "local", DurationHours: 5, LimitUSD: 30, ResetAt: now.Add(5 * time.Hour)},
				{ID: "7d_local", LabelZh: "周限窗口", LabelEn: "Weekly Window", GroupTag: "local", DurationHours: 168, LimitUSD: 200, ResetAt: now.Add(7 * 24 * time.Hour)},
			}
		},
	},
}

func findPlatformSpec(id string) PlatformSpec {
	norm := strings.ToLower(strings.TrimSpace(id))
	for _, sp := range platformCatalog {
		if sp.ID == norm {
			return sp
		}
	}
	return platformCatalog[len(platformCatalog)-1]
}

func currencySymbol(cur string) string {
	switch strings.ToUpper(strings.TrimSpace(cur)) {
	case "CNY", "RMB", "¥":
		return "¥"
	case "EUR", "€":
		return "€"
	default:
		return "$"
	}
}

func formatCompactTokens(n int64) string {
	if n < 0 {
		n = 0
	}
	switch {
	case n >= 1_000_000_000:
		return fmt.Sprintf("%.2fB", float64(n)/1_000_000_000)
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

func formatResetCountdown(resetAt, now time.Time) string {
	if resetAt.IsZero() {
		return "未设定重置"
	}
	rem := resetAt.Sub(now)
	if rem <= 0 {
		return "即将重置"
	}
	totalMins := int(rem.Minutes())
	if totalMins < 1 {
		return "1分钟内重置"
	}
	days := totalMins / (24 * 60)
	hours := (totalMins % (24 * 60)) / 60
	mins := totalMins % 60
	switch {
	case days > 0:
		return fmt.Sprintf("%d天 %d小时后重置", days, hours)
	case hours > 0 && mins > 0:
		return fmt.Sprintf("%d小时 %d分后重置", hours, mins)
	case hours > 0:
		return fmt.Sprintf("%d小时后重置", hours)
	default:
		return fmt.Sprintf("%d分钟后重置", mins)
	}
}

func matchModelPatterns(model, patternList string) bool {
	pList := strings.TrimSpace(patternList)
	if pList == "" || pList == "*" {
		return true
	}
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return true
	}
	for _, raw := range strings.Split(pList, ",") {
		pat := strings.ToLower(strings.TrimSpace(raw))
		if pat == "" {
			continue
		}
		if pat == "*" || pat == m {
			return true
		}
		if strings.HasSuffix(pat, "*") && strings.HasPrefix(m, strings.TrimSuffix(pat, "*")) {
			return true
		}
		if strings.HasPrefix(pat, "*") && strings.HasSuffix(m, strings.TrimPrefix(pat, "*")) {
			return true
		}
		if strings.Contains(m, strings.Trim(pat, "*")) {
			return true
		}
	}
	return false
}
