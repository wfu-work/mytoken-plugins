// Package sdui provides a fluent, zero-dependency Go builder for myToken's
// Meso Server/Plugin-Driven Native UI (SDUI) trees, named Slots, UI Patches,
// and interaction responses.
package sdui

// Hard safety bounds enforced by the myToken host SDUI broker.
const (
	MaxTreeNodes = 2000
	MaxTreeDepth = 24
)

// NodeKind enumerates the Meso-faithful native UI primitives.
type NodeKind string

const (
	NodeColumn       NodeKind = "column"
	NodeRow          NodeKind = "row"
	NodeGrid         NodeKind = "grid"
	NodeSplitPane    NodeKind = "split_pane"
	NodeScroll       NodeKind = "scroll"
	NodeMesoCard     NodeKind = "meso_card"
	NodeInsetGroup   NodeKind = "inset_group"
	NodeDivider      NodeKind = "divider"
	NodeSpacer       NodeKind = "spacer"
	NodeText         NodeKind = "text"
	NodeKpiMetric    NodeKind = "kpi_metric"
	NodeStatusPill   NodeKind = "status_pill"
	NodeBadge        NodeKind = "badge"
	NodeKeyValueRow  NodeKind = "key_value_row"
	NodeDataTable    NodeKind = "data_table"
	NodeProgress     NodeKind = "progress"
	NodeChart        NodeKind = "chart"
	NodeMarkdown     NodeKind = "markdown"
	NodeCanvas2D     NodeKind = "canvas2d"
	NodeSettingRow   NodeKind = "setting_row"
	NodeButton       NodeKind = "button"
	NodeSegmented    NodeKind = "segmented"
	NodeSwitch       NodeKind = "switch"
	NodeInput        NodeKind = "input"
	NodeSecretInput  NodeKind = "secret_input"
	NodeSelect       NodeKind = "select"
	NodeSlider       NodeKind = "slider"
	NodeCodeEditor   NodeKind = "code_editor"
	NodeFileDrop     NodeKind = "file_drop"
	NodeQRCode       NodeKind = "qr_code"
	NodeModal        NodeKind = "modal"
	NodeConfirmDialog NodeKind = "confirm_dialog"
	NodeExternalLink NodeKind = "external_link"
)

// Tone aligns plugin visual accents with Meso's semantic palette.
type Tone string

const (
	ToneNeutral Tone = "neutral"
	ToneAccent  Tone = "accent"
	ToneSuccess Tone = "success"
	ToneWarning Tone = "warning"
	ToneDanger  Tone = "danger"
)

// SlotID identifies stable named injection points exposed by the host shell.
type SlotID string

const (
	SlotSidebarTopWidget        SlotID = "shell.sidebar.top_widget"
	SlotSidebarFooterWidget     SlotID = "shell.sidebar.footer_widget"
	SlotTitlebarActions         SlotID = "shell.titlebar.actions"
	SlotHomeTopologyLeft        SlotID = "home.topology.left_nodes"
	SlotHomeTopologyRight       SlotID = "home.topology.right_nodes"
	SlotHomeBentoCards          SlotID = "home.bento.cards"
	SlotProvidersToolbarActions SlotID = "providers.toolbar.actions"
	SlotProvidersRowBadges      SlotID = "providers.row.badges"
	SlotProvidersRowActions     SlotID = "providers.row.actions"
	SlotProvidersDetailTabs     SlotID = "providers.detail.tabs"
	SlotKeysRowActions          SlotID = "keys.row.actions"
	SlotKeysCreateFormExtra     SlotID = "keys.create_form.fields"
	SlotUsageSummaryCards       SlotID = "usage.summary.cards"
	SlotUsageDetailSections     SlotID = "usage.detail.sections"
	SlotBillingCheckoutMethods  SlotID = "billing.checkout.methods"
	SlotBillingOverviewCards    SlotID = "billing.overview.cards"
	SlotDesktopMenuBarQuickRows SlotID = "desktop.menubar.quick_rows"
)

// PatchOp enumerates declarative host UI modifications.
type PatchOp string

const (
	PatchInsertColumn  PatchOp = "insert_column"
	PatchHideColumn    PatchOp = "hide_column"
	PatchReorderColumn PatchOp = "reorder_column"
	PatchHideNavItem   PatchOp = "hide_item"
	PatchRenameNavItem PatchOp = "rename_item"
	PatchAppendSection PatchOp = "append_section"
	PatchOverrideSlot  PatchOp = "override_slot"
	PatchOverrideTheme PatchOp = "override_theme"
)

// UINode is a recursive declarative Meso component rendered natively by MyGo.
type UINode struct {
	ID       string         `json:"id,omitempty"`
	Kind     NodeKind       `json:"kind"`
	Props    map[string]any `json:"props,omitempty"`
	ActionID string         `json:"action_id,omitempty"`
	BindKey  string         `json:"bind_key,omitempty"`
	Tone     Tone           `json:"tone,omitempty"`
	Children []UINode       `json:"children,omitempty"`
}

// WithID sets the node's stable identifier.
func (n UINode) WithID(id string) UINode {
	n.ID = id
	return n
}

// WithTone sets the semantic Tone of the node.
func (n UINode) WithTone(t Tone) UINode {
	n.Tone = t
	return n
}

// WithAction sets the ActionID dispatched when the user interacts with the node.
func (n UINode) WithAction(actionID string) UINode {
	n.ActionID = actionID
	return n
}

// WithBindKey sets the local form binding key.
func (n UINode) WithBindKey(key string) UINode {
	n.BindKey = key
	return n
}

// WithProp sets a single property on the node (cloning Props map to keep builders immutable).
func (n UINode) WithProp(key string, val any) UINode {
	cp := make(map[string]any, len(n.Props)+1)
	for k, v := range n.Props {
		cp[k] = v
	}
	cp[key] = val
	n.Props = cp
	return n
}

// WithChildren appends child nodes.
func (n UINode) WithChildren(children ...UINode) UINode {
	out := make([]UINode, 0, len(n.Children)+len(children))
	out = append(out, n.Children...)
	out = append(out, children...)
	n.Children = out
	return n
}

// TableColumnSpec describes a column in a DataTable or TableInsertColumnPatch.
type TableColumnSpec struct {
	ID       string  `json:"id"`
	TitleZh  string  `json:"title_zh"`
	TitleEn  string  `json:"title_en"`
	Width    float32 `json:"width,omitempty"`
	Renderer string  `json:"renderer"`
}

// FormFieldSpec describes an injected form field.
type FormFieldSpec struct {
	Key        string   `json:"key"`
	LabelZh    string   `json:"label_zh"`
	LabelEn    string   `json:"label_en"`
	SubtitleZh string   `json:"subtitle_zh,omitempty"`
	SubtitleEn string   `json:"subtitle_en,omitempty"`
	InputKind  string   `json:"input_kind"`
	Options    []string `json:"options,omitempty"`
	DefaultVal any      `json:"default_val,omitempty"`
	Required   bool     `json:"required,omitempty"`
}

// ThemeOverride configures zero-code white-label branding.
type ThemeOverride struct {
	AppName     string `json:"app_name,omitempty"`
	LogoSVG     string `json:"logo_svg,omitempty"`
	AccentLight string `json:"accent_light,omitempty"`
	AccentDark  string `json:"accent_dark,omitempty"`
	FooterText  string `json:"footer_text,omitempty"`
}

// UIPatch is a single declarative host-UI modification contributed by a plugin.
type UIPatch struct {
	ID          string           `json:"id"`
	PluginID    string           `json:"plugin_id,omitempty"`
	Target      string           `json:"target"`
	Op          PatchOp          `json:"op"`
	Priority    int              `json:"priority,omitempty"`
	Enabled     bool             `json:"enabled"`
	Description string           `json:"description,omitempty"`
	AfterID     string           `json:"after_id,omitempty"`
	ItemID      string           `json:"item_id,omitempty"`
	LabelZh     string           `json:"label_zh,omitempty"`
	LabelEn     string           `json:"label_en,omitempty"`
	Column      *TableColumnSpec `json:"column,omitempty"`
	Fields      []FormFieldSpec  `json:"fields,omitempty"`
	Theme       *ThemeOverride   `json:"theme,omitempty"`
	Replacement *UINode          `json:"replacement,omitempty"`
}

// UIEvent is dispatched from MyGo when a user interacts with a plugin SDUI control.
type UIEvent struct {
	PluginID   string         `json:"plugin_id"`
	ViewID     string         `json:"view_id"`
	ActionID   string         `json:"action_id"`
	ContextID  string         `json:"context_id,omitempty"`
	FormValues map[string]any `json:"form_values,omitempty"`
}

// NodeDelta updates a specific UINode by ID without rebuilding an entire view.
type NodeDelta struct {
	TargetNodeID string  `json:"target_node_id"`
	Op           string  `json:"op"` // "replace" | "remove" | "append_child"
	Node         *UINode `json:"node,omitempty"`
}

// ToastMessage triggers a Meso top-right pill notification.
type ToastMessage struct {
	Text string `json:"text"`
	Tone Tone   `json:"tone"`
}

// PickedFile represents a local text file selected or dropped into a NodeFileDrop widget.
type PickedFile struct {
	Name    string `json:"name"`
	Path    string `json:"path,omitempty"`
	Content string `json:"content,omitempty"`
	Size    int64  `json:"size,omitempty"`
}

// FileDownload triggers a native save dialog (Desktop) or file download (Web).
type FileDownload struct {
	Filename  string `json:"filename"`
	MimeType  string `json:"mime_type,omitempty"`
	Content   string `json:"content"`
	Sensitive bool   `json:"sensitive,omitempty"`
}

// UIResponse is returned by a plugin after rendering a view or handling a UIEvent.
type UIResponse struct {
	Root        *UINode       `json:"root,omitempty"`
	Deltas      []NodeDelta   `json:"deltas,omitempty"`
	Toast       *ToastMessage `json:"toast,omitempty"`
	NavigateTo  string        `json:"navigate_to,omitempty"`
	RefreshHost []string      `json:"refresh_host,omitempty"`
	Download    *FileDownload `json:"download,omitempty"`
	CopyText    string        `json:"copy_text,omitempty"`
}

// --- Fluent Meso SDUI Primitive Builders ---

// MesoCard creates a 13pt-radius Meso surface card with optional title and children.
func MesoCard(title string, children ...UINode) UINode {
	props := map[string]any{}
	if title != "" {
		props["title"] = title
	}
	return UINode{Kind: NodeMesoCard, Props: props, Children: children}
}

// Column arranges child nodes vertically.
func Column(children ...UINode) UINode {
	return UINode{Kind: NodeColumn, Children: children}
}

// Row arranges child nodes horizontally.
func Row(children ...UINode) UINode {
	return UINode{Kind: NodeRow, Children: children}
}

// Grid arranges child nodes in a multi-column Bento grid.
func Grid(columns int, children ...UINode) UINode {
	return UINode{Kind: NodeGrid, Props: map[string]any{"columns": columns}, Children: children}
}

// InsetGroup creates a grouped Meso settings inset container.
func InsetGroup(title string, children ...UINode) UINode {
	props := map[string]any{}
	if title != "" {
		props["title"] = title
	}
	return UINode{Kind: NodeInsetGroup, Props: props, Children: children}
}

// Divider renders a 0.5pt hairline divider.
func Divider() UINode { return UINode{Kind: NodeDivider} }

// Spacer inserts empty layout spacing in points.
func Spacer(points float64) UINode {
	return UINode{Kind: NodeSpacer, Props: map[string]any{"size": points}}
}

// Text renders an optical-weight Meso text label.
func Text(text string) UINode {
	return UINode{Kind: NodeText, Props: map[string]any{"text": text}}
}

// KeyValueRow renders a Meso two-column label/value metadata row.
func KeyValueRow(label, value string) UINode {
	return UINode{
		Kind: NodeKeyValueRow,
		Props: map[string]any{
			"label": label,
			"value": value,
		},
	}
}

// StatusPill renders a semantic Meso status capsule.
func StatusPill(label string, tone Tone) UINode {
	return UINode{
		Kind:  NodeStatusPill,
		Tone:  tone,
		Props: map[string]any{"label": label},
	}
}

// Badge renders a compact inline badge.
func Badge(text string, tone Tone) UINode {
	return UINode{
		Kind:  NodeBadge,
		Tone:  tone,
		Props: map[string]any{"text": text},
	}
}

// KpiMetric renders a tabular-numeral KPI metric widget.
func KpiMetric(label, value, subtitle string, tone Tone) UINode {
	props := map[string]any{
		"label": label,
		"value": value,
	}
	if subtitle != "" {
		props["subtitle"] = subtitle
	}
	return UINode{Kind: NodeKpiMetric, Tone: tone, Props: props}
}

// QuotaProgress renders a Meso dual-segment quota progress bar with actual (solid)
// and optional reserved (purple diagonal-striped) usage segments, threshold coloring,
// and optional legend.
func QuotaProgress(label, detail, rightText string, actualPct, reservedPct float64) UINode {
	props := map[string]any{
		"label":        label,
		"actual_pct":   actualPct,
		"reserved_pct": reservedPct,
		"warn_pct":     80.0,
		"danger_pct":   90.0,
	}
	if detail != "" {
		props["detail"] = detail
	}
	if rightText != "" {
		props["right_text"] = rightText
	}
	return UINode{Kind: NodeProgress, Props: props}
}

// Chart renders a native MyGo ui/chart (line | bar | area | donut).
func Chart(chartType, title string, series any) UINode {
	props := map[string]any{
		"chart_type": chartType,
		"series":     series,
	}
	if title != "" {
		props["title"] = title
	}
	return UINode{Kind: NodeChart, Props: props}
}

// Markdown renders native MyGo streaming Markdown content.
func Markdown(content string) UINode {
	return UINode{Kind: NodeMarkdown, Props: map[string]any{"content": content}}
}

// SettingRow creates a Meso settings row with title, subtitle, and trailing control.
func SettingRow(title, subtitle string, control UINode) UINode {
	props := map[string]any{"title": title}
	if subtitle != "" {
		props["subtitle"] = subtitle
	}
	return UINode{
		Kind:     NodeSettingRow,
		Props:    props,
		Children: []UINode{control},
	}
}

// Switch creates a toggle control bound to bindKey.
func Switch(bindKey string, checked bool) UINode {
	return UINode{
		Kind:    NodeSwitch,
		BindKey: bindKey,
		Props:   map[string]any{"checked": checked},
	}
}

// Button creates a clickable Meso button triggering actionID.
func Button(label, actionID string, tone Tone) UINode {
	return UINode{
		Kind:     NodeButton,
		ActionID: actionID,
		Tone:     tone,
		Props:    map[string]any{"label": label},
	}
}

// Segmented creates Meso's signature inverted segmented control.
func Segmented(bindKey string, options []string, selected string) UINode {
	return UINode{
		Kind:    NodeSegmented,
		BindKey: bindKey,
		Props: map[string]any{
			"options":  options,
			"selected": selected,
		},
	}
}

// Input creates a text input control bound to bindKey.
func Input(bindKey, placeholder, value string) UINode {
	return UINode{
		Kind:    NodeInput,
		BindKey: bindKey,
		Props: map[string]any{
			"placeholder": placeholder,
			"value":       value,
		},
	}
}

// SecretInput creates a masked secret input control bound to bindKey.
func SecretInput(bindKey, placeholder string) UINode {
	return UINode{
		Kind:    NodeSecretInput,
		BindKey: bindKey,
		Props:   map[string]any{"placeholder": placeholder},
	}
}

// SelectOption defines an explicit value/label option entry for SelectWithOptions.
type SelectOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// Select creates a dropdown selection control bound to bindKey.
func Select(bindKey string, options []string, selected string) UINode {
	return UINode{
		Kind:    NodeSelect,
		BindKey: bindKey,
		Props: map[string]any{
			"options":  options,
			"selected": selected,
		},
	}
}

// SelectWithOptions creates a dropdown selection control with distinct values and display labels.
func SelectWithOptions(bindKey string, options []SelectOption, selected string) UINode {
	opts := make([]map[string]any, 0, len(options))
	for _, o := range options {
		opts = append(opts, map[string]any{
			"value": o.Value,
			"label": o.Label,
		})
	}
	return UINode{
		Kind:    NodeSelect,
		BindKey: bindKey,
		Props: map[string]any{
			"options":  opts,
			"value":    selected,
			"selected": selected,
		},
	}
}

// DataTable renders a virtualized Meso data table.
func DataTable(columns []TableColumnSpec, rows []map[string]any) UINode {
	return UINode{
		Kind: NodeDataTable,
		Props: map[string]any{
			"columns": columns,
			"rows":    rows,
		},
	}
}

// QRCode renders a native vector QR code widget (e.g. for checkout or OAuth device login).
func QRCode(content, caption string) UINode {
	props := map[string]any{"content": content}
	if caption != "" {
		props["caption"] = caption
	}
	return UINode{Kind: NodeQRCode, Props: props}
}

// ExternalLink renders a clickable external link that opens in the user's browser.
func ExternalLink(label, url string) UINode {
	return UINode{
		Kind: NodeExternalLink,
		Props: map[string]any{
			"label": label,
			"url":   url,
		},
	}
}

// FileDrop renders a native drag-and-drop & file-picker zone bound to bindKey.
func FileDrop(bindKey, label, hint string) UINode {
	props := map[string]any{
		"label": label,
	}
	if hint != "" {
		props["hint"] = hint
	}
	return UINode{
		Kind:    NodeFileDrop,
		BindKey: bindKey,
		Props:   props,
	}
}

// --- Declarative UI Patch Builders ---

// TableInsertColumnPatch builds a PatchInsertColumn targeting a host table (e.g. "v1:table:usage_logs").
func TableInsertColumnPatch(id, target, afterID string, col TableColumnSpec) UIPatch {
	c := col
	return UIPatch{
		ID:      id,
		Target:  target,
		Op:      PatchInsertColumn,
		AfterID: afterID,
		Column:  &c,
		Enabled: true,
	}
}

// NavHidePatch builds a PatchHideNavItem targeting "v1:nav:sidebar".
func NavHidePatch(id, itemID string) UIPatch {
	return UIPatch{
		ID:      id,
		Target:  "v1:nav:sidebar",
		Op:      PatchHideNavItem,
		ItemID:  itemID,
		Enabled: true,
	}
}

// NavRenamePatch builds a PatchRenameNavItem targeting "v1:nav:sidebar".
func NavRenamePatch(id, itemID, labelZh, labelEn string) UIPatch {
	return UIPatch{
		ID:      id,
		Target:  "v1:nav:sidebar",
		Op:      PatchRenameNavItem,
		ItemID:  itemID,
		LabelZh: labelZh,
		LabelEn: labelEn,
		Enabled: true,
	}
}

// ThemeOverridePatch builds a PatchOverrideTheme targeting "v1:theme:brand".
func ThemeOverridePatch(id string, theme ThemeOverride) UIPatch {
	t := theme
	return UIPatch{
		ID:      id,
		Target:  "v1:theme:brand",
		Op:      PatchOverrideTheme,
		Theme:   &t,
		Enabled: true,
	}
}

// --- Response Builder ---

// Response creates a UIResponse with an optional root UINode.
func Response(root *UINode) *UIResponse {
	return &UIResponse{Root: root}
}

// WithToast attaches a Meso top-right pill toast notification to the response.
func (r *UIResponse) WithToast(text string, tone Tone) *UIResponse {
	r.Toast = &ToastMessage{Text: text, Tone: tone}
	return r
}

// WithDelta appends an incremental NodeDelta patch to the response.
func (r *UIResponse) WithDelta(delta NodeDelta) *UIResponse {
	r.Deltas = append(r.Deltas, delta)
	return r
}

// WithNavigate instructs the host UI to navigate to route.
func (r *UIResponse) WithNavigate(route string) *UIResponse {
	r.NavigateTo = route
	return r
}

// WithRefresh instructs the host UI to refresh one or more data domains (e.g. "providers", "keys").
func (r *UIResponse) WithRefresh(targets ...string) *UIResponse {
	r.RefreshHost = append(r.RefreshHost, targets...)
	return r
}

// WithDownload instructs the host UI to prompt a local Save dialog (Desktop) or trigger a file download (Web).
func (r *UIResponse) WithDownload(filename, mimeType, content string, sensitive bool) *UIResponse {
	r.Download = &FileDownload{
		Filename:  filename,
		MimeType:  mimeType,
		Content:   content,
		Sensitive: sensitive,
	}
	return r
}

// WithCopyText instructs the host UI to write text into the system clipboard.
func (r *UIResponse) WithCopyText(text string) *UIResponse {
	r.CopyText = text
	return r
}
