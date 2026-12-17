package session

const (
	Passed        = "passed"
	Failed        = "failed"
	Unverifiable  = "unverifiable"
	NotApplicable = "not_applicable"
)

// Verification is a private turn receipt. Only status and count enter run metrics.
// ActionSeq binds the candidate answer; SourceSeq points to an optional tool receipt.
type Verification struct {
	ActionSeq int64  `json:"action_seq"`
	SourceSeq int64  `json:"source_seq,omitempty"`
	Kind      string `json:"kind"`
	Status    string `json:"status"`
	Code      string `json:"code"`
	Field     string `json:"field,omitempty"`
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
}

// Keep diagnostics actionable without copying arbitrary reader errors or content.
var verificationHints = map[string]string{
	"ok":                "已通过声明的检查",
	"invalid_text":      "请提供非空 UTF-8 文本，不能包含 NUL。",
	"invalid_json":      "请仅输出一个合法的 UTF-8 JSON 值，不要添加 Markdown 或说明。",
	"missing_field":     "请在 JSON 对象顶层补齐指定字段。",
	"missing":           "未找到指定产物，请核实交付位置。",
	"denied":            "请核实产物归属、当前授权和引用范围。",
	"invalid_reference": "未获得唯一的本次生成回执，请核实来源。",
	"metadata_mismatch": "实际字节数或尺寸与生成回执不符，请核实版本。",
	"invalid_png":       "请检查 PNG 格式、完整性及解码限制。",
	"wrong_size":        "请核对要求的图片尺寸。",
	"too_large":         "文件超过验证大小限制。",
	"no_reader":         "缺少授权读取器，不能仅凭引用确认内容。",
	"read_error":        "读取未确认，请检查存储服务。",
	"timeout":           "验证超时，请先核实已有产物。",
	"canceled":          "验证被取消，请先核实已有产物。",
	"validator_error":   "验证器异常，请核实已有产物。",
}

func (v Verification) Hint() string { return verificationHints[v.Code] }

func (end TurnEnd) checkVerification() error {
	v := end.Verification
	if v == nil {
		return nil
	}
	if end.Checkpoint == nil || v.ActionSeq <= 0 || v.SourceSeq < 0 || v.SourceSeq >= v.ActionSeq || v.Hint() == "" || (v.Kind != "text" && v.Kind != "json" && v.Kind != "png") || len(v.Field) > 128 {
		return ErrCorrupt
	}
	switch v.Status {
	case Passed:
		if end.Reason != ReasonModelStopped || v.Code != "ok" {
			return ErrCorrupt
		}
	case Failed, Unverifiable:
		if v.Code == "ok" || (end.Reason != ReasonError && end.Reason != ReasonBudget && !(end.Reason == ReasonContinue && v.Repairable())) {
			return ErrCorrupt
		}
	default:
		return ErrCorrupt
	}
	return nil
}

func (v Verification) Repairable() bool {
	return v.Status == Failed && (v.Code == "invalid_text" || v.Code == "invalid_json" || v.Code == "missing_field")
}
