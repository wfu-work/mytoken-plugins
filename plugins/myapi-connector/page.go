package main

import (
	"context"
	"encoding/json"
	"fmt"
	ui "mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
	"strings"
	"time"
)

// The local host owns all secrets and permissions. This sidecar is stateless.
type page struct{}
type item struct {
	ID, Label, Name, Origin, Owner, State, Code, URL, Action string
	Windows                                                  []struct {
		Source    string
		Models    []string
		Period    int        `json:"period_hours"`
		Remaining float64    `json:"remaining_pct"`
		Reserved  float64    `json:"reserved_pct"`
		Reset     *time.Time `json:"reset_at"`
	}
	Models                   []string
	KeepPercent, Concurrency int
	Shareable                bool
}
type state struct {
	Items   []item
	Options []struct{ ID, Label string }
	Hint    string
}

func (page) GetPatches(context.Context) ([]ui.UIPatch, error) { return nil, nil }
func (page) RenderView(context.Context, sidecar.ViewRequest) (*ui.UIResponse, error) {
	root := ui.MesoCard("连接 myAPI", ui.Text("请升级到支持 M5 设备授权的 myToken，再从管理员账号打开此页面。"))
	return ui.Response(&root), nil
}
func (p page) HandleEvent(ctx context.Context, ev ui.UIEvent) (*ui.UIResponse, error) {
	var v state
	raw, e := json.Marshal(ev.FormValues["state"])
	if ev.ActionID != "host.render" || e != nil || json.Unmarshal(raw, &v) != nil {
		return p.RenderView(ctx, sidecar.ViewRequest{})
	}
	blocks := []ui.UINode{
		ui.Row(ui.Text("已授权的分组"), ui.Spacer(8), ui.Button("刷新连接状态", "refresh", ui.ToneAccent)),
	}
	if v.Hint != "" {
		blocks = append(blocks, ui.StatusPill(v.Hint, ui.ToneWarning))
	}
	for _, it := range v.Items {
		blocks = append(blocks, card(it))
	}
	if len(v.Items) == 0 {
		blocks = append(blocks, ui.Text("尚未连接。请在本机创建专用单组密钥，再选择要授权的模型。"))
	}
	blocks = append(blocks, form(v))
	root := ui.Column(blocks...)
	return ui.Response(&root), nil
}

func card(it item) ui.UINode {
	tone := ui.ToneNeutral
	if it.State == "在线" {
		tone = ui.ToneSuccess
	}
	who := "仅本人"
	if it.Shareable {
		who = "允许受控共享"
	}
	rows := []ui.UINode{
		ui.Row(ui.StatusPill(it.State, tone), ui.Badge(who, ui.ToneNeutral)),
		ui.KeyValueRow("目标站点", it.Origin),
		ui.KeyValueRow("模型", strings.Join(it.Models, " · ")),
		ui.KeyValueRow("本机限制", fmt.Sprintf("并发 %d  ·  保留 %d%%", it.Concurrency, it.KeepPercent)),
	}
	if it.Label != "" {
		rows = append(rows, ui.KeyValueRow("本机授权", it.Label))
	}
	if it.Owner != "" {
		rows = append(rows, ui.KeyValueRow("接收账号", it.Owner))
	}
	for _, w := range it.Windows {
		source := "本机估算"
		if w.Source == "upstream" {
			source = "上游实测"
		}
		value := fmt.Sprintf("%s · 剩余 %.1f%% · 已预占 %.1f%%", source, w.Remaining, w.Reserved)
		if w.Reset != nil {
			value += " · " + w.Reset.Local().Format("01-02 15:04") + " 重置"
		}
		rows = append(rows, ui.KeyValueRow(fmt.Sprintf("%d 小时 · %s", w.Period, strings.Join(w.Models, ", ")), value))
	}
	if it.State == "在线" && len(it.Windows) == 0 {
		rows = append(rows, ui.Text("未取得可上报的额度窗口，请检查额度监控的供应商绑定与探测结果。"))
	}
	buttons := []ui.UINode{}
	button := func(label, action string, t ui.Tone) {
		buttons = append(buttons, ui.Button(label, action+":"+it.ID, t))
	}
	switch it.Action {
	case "check":
		rows = append(rows, ui.KeyValueRow("一次性配对码", it.Code), ui.Text("登录上方站点，在「我的账号 → 添加账号 → 连接 myToken」输入配对码。"))
		button("已输入，检查授权", "check", ui.ToneAccent)
	case "approve":
		rows = append(rows, ui.Text("请核对站点和接收账号。确认后，远端即可使用上述模型并查看额度摘要。"))
		button("确认并连接", "approve", ui.ToneAccent)
	case "resume":
		button("恢复连接", "resume", ui.ToneAccent)
	case "pause":
		button("暂停连接", "pause", ui.ToneNeutral)
	}
	if it.Code != "" {
		button("取消配对", "remove", ui.ToneNeutral)
	} else {
		button("解除授权", "remove", ui.ToneDanger)
	}
	rows = append(rows, ui.Row(buttons...))
	return ui.MesoCard(it.Name, rows...)
}

func form(v state) ui.UINode {
	rows := []ui.UINode{
		ui.Text("专用密钥仅保存在本机。日预算、RPM 和有效期沿用该密钥设置。"),
	}
	if len(v.Options) == 0 {
		return ui.MesoCard("新建授权", ui.Text("未找到尚未绑定的密钥。请创建无跨组回退、无模型重定向的标准单组密钥。"))
	}
	var options []ui.SelectOption
	for _, k := range v.Options {
		options = append(options, ui.SelectOption{Value: k.ID, Label: k.Label})
	}
	rows = append(rows,
		ui.SettingRow("myAPI 站点", "只连接你信任的服务", ui.Input("origin", "https://api.example.com", "")),
		ui.SettingRow("授权名称", "将在 myAPI 账号列表展示", ui.Input("name", "设备和分组别名", "个人网关")),
		ui.SettingRow("本机分组与密钥", "不支持自动路由与跨组回退", ui.SelectWithOptions("key", options, options[0].Value)),
		ui.SettingRow("授权模型", "使用精确模型 ID，以逗号分隔", ui.Input("models", "gpt-4o-mini, gpt-5", "")),
		ui.SettingRow("连接并发", "同时受本机密钥上限约束", ui.Select("concurrency", []string{"1", "2", "3", "4"}, "1")),
		ui.SettingRow("个人保留比例 (%)", "设为正数时，缺少有效额度的来源暂停供给", ui.Input("keep", "0 至 99", "0")),
		ui.SettingRow("允许受控共享", "仅适用于已核准转供和独立计量的专用 API 上游", ui.Switch("shareable", false)),
		ui.Text("远端请求会在本机执行。请勿授权包含私人上下文或可执行工具的来源。"),
		ui.Button("获取配对码", "begin", ui.ToneAccent))
	return ui.MesoCard("新建授权", rows...)
}
