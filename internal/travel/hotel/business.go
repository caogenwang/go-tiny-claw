package hotel

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
	travelrun "github.com/caogenwang/go-tiny-claw/internal/travel/run"
)

var missingFields = []string{"city", "check_in", "check_out", "guests", "nightly_budget_fen"}

// Business takes a trusted source and clock. The caller sets the clock's transit
// timezone; date strings in tool arguments never select that timezone.
func Business(source OfferSource, now func() time.Time) business.Business {
	return business.Business{
		Name: "travel-hotel",
		Tools: func(string) []tools.BaseTool {
			return []tools.BaseTool{searchTool{source: source, now: now, timeout: 2 * time.Second}}
		},
		Policy: travelrun.ReadOnlyPolicy(SearchTool),
		Prompt: business.PromptLayers{
			Role: "你是只读酒店推荐助手。没有订单或支付权限。",
			Playbook: `不得猜测城市、日期、人数和每晚预算。缺项直接返回 {"kind":"clarify","missing":["guests"]}；字段名用工具参数名。
信息齐全时将日期转成 YYYY-MM-DD，人民币预算转成分，按要求搜索。商圈未指定传空字符串；仅在用户要求时把 free_cancel 置为 true。
只从工具回执选择，返回 {"kind":"recommend","search_ref":"...","offer_id":"..."}，不要在 JSON 里自行填写价格或条款。
只有回执 complete=true 且 offers 为空才可返回 {"kind":"no_offers","search_ref":"..."}；查询失败或仅有部分空结果返回 {"kind":"unavailable"}。最终只写 JSON 对象。`,
			Dynamic: func(business.State) string {
				t := now()
				return fmt.Sprintf("宿主基准日期：%s；时区：%s。", t.Format(time.DateOnly), t.Location())
			},
		},
	}
}

// BoundBusiness uses a host-validated query for a single read-only run. The
// model may trigger that query, but cannot change it through tool arguments.
func BoundBusiness(source OfferSource, now func() time.Time, query SearchQuery) (business.Business, error) {
	if source == nil || now == nil {
		return business.Business{}, ErrSearchUnavailable
	}
	if err := query.validate(now()); err != nil {
		return business.Business{}, err
	}
	return business.Business{
		Name: "travel-hotel-bound",
		Tools: func(string) []tools.BaseTool {
			return []tools.BaseTool{searchTool{source: source, now: now, timeout: 2 * time.Second, bound: &query}}
		},
		Policy: func(ctx context.Context, call policy.Call) policy.Verdict {
			if ctx.Err() == nil && call.Known && !call.SideEffect && call.Tool == SearchTool && emptySearchArguments(call.Arguments) {
				return policy.Verdict{Decision: policy.Allow}
			}
			return policy.Verdict{Decision: policy.Deny, Reason: "宿主绑定查询只允许调用只读查询并传空对象"}
		},
		Prompt: business.PromptLayers{
			Role: "你是只读酒店推荐助手，没有下单或支付权限。",
			Playbook: `使用 {} 调用酒店查询工具，查询条件由宿主固定。不要补问、改写条件或自行填写价格和条款。
只从本次成功回执选择，返回 {"kind":"recommend","search_ref":"...","offer_id":"..."}。
只有回执 complete=true 且 offers 为空才返回 {"kind":"no_offers","search_ref":"..."}；查询失败或仅有部分空结果返回 {"kind":"unavailable"}。最终只写 JSON 对象。`,
		},
	}, nil
}

type searchTool struct {
	source  OfferSource
	now     func() time.Time
	timeout time.Duration
	bound   *SearchQuery // Non-nil only for the host-bound, empty-arguments tool.
}

func (searchTool) Name() string { return SearchTool }

func (t searchTool) Definition() schema.ToolDefinition {
	if t.bound != nil {
		return schema.ToolDefinition{
			Name: SearchTool, Description: "按宿主绑定的条件查询模拟酒店报价；没有下单能力",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		}
	}
	return schema.ToolDefinition{
		Name: SearchTool, Description: "按约束查询模拟酒店报价；没有下单能力",
		InputSchema: map[string]any{
			"type": "object", "additionalProperties": false,
			"properties": map[string]any{
				"city":               map[string]any{"type": "string"},
				"area":               map[string]any{"type": "string"},
				"check_in":           map[string]any{"type": "string", "format": "date"},
				"check_out":          map[string]any{"type": "string", "format": "date"},
				"guests":             map[string]any{"type": "integer", "minimum": 1, "maximum": 8},
				"nightly_budget_fen": map[string]any{"type": "integer", "minimum": 1, "maximum": 10_000_000},
				"free_cancel":        map[string]any{"type": "boolean"},
			},
			"required": missingFields,
		},
	}
}

func (searchTool) Spec() tools.ToolSpec { return tools.ToolSpec{SideEffect: false} }

func (t searchTool) Meta() schema.ToolMeta {
	return schema.ToolMeta{SideEffect: schema.SideEffectRead, Timeout: t.timeout, Idempotent: true}
}

func (t searchTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	if len(args) > 1024 {
		return "", errkind.Errorf(errkind.InvalidArgs, "查询参数过长")
	}
	var q SearchQuery
	if t.bound != nil {
		if !emptySearchArguments(args) {
			return "", errkind.Errorf(errkind.InvalidArgs, "宿主绑定查询只接受空对象")
		}
		q = *t.bound
	} else if err := travelrun.DecodeObject(string(args), &q); err != nil {
		return "", errkind.Errorf(errkind.InvalidArgs, "酒店查询参数格式错误")
	}
	if err := q.validate(t.now()); err != nil {
		return "", errkind.Wrap(errkind.InvalidArgs, err)
	}
	if err := ctx.Err(); err != nil {
		return "", errkind.Wrap(contextKind(err), err)
	}
	result, err := t.source.Search(ctx, q)
	if err != nil {
		if ctx.Err() != nil {
			return "", errkind.Wrap(contextKind(ctx.Err()), ctx.Err())
		}
		return "", errkind.Wrap(errkind.Network, ErrSearchUnavailable)
	}
	// A successful response can still contain unsuitable offers. Unknown fields
	// and duplicates must not turn into a definitive negative search outcome.
	now := t.now()
	receipt := SearchReceipt{Ref: "search_" + rand.Text(), Query: q, SearchResult: SearchResult{Offers: []Offer{}, Complete: result.Complete}}
	seen := make(map[string]bool, len(result.Offers))
	for _, o := range result.Offers {
		if !textOK(o.ID, 100) || seen[o.ID] || !textOK(o.Hotel, 160) || !textOK(o.Room, 120) || !textOK(o.CancelTerms, 320) || o.ExpiresAt.IsZero() || o.TotalFen <= 0 || o.Currency == "" || o.Capacity < 1 || !textOK(o.City, 120) || o.CheckIn == "" || o.CheckOut == "" {
			return "", errkind.Wrap(errkind.Internal, ErrSearchUnavailable)
		}
		seen[o.ID] = true
		if o.matches(q, now) {
			receipt.Offers = append(receipt.Offers, o)
		}
	}
	body, err := json.Marshal(receipt)
	if err != nil || len(body) > travelrun.MaxReceiptBytes {
		return "", errkind.Wrap(errkind.Internal, ErrSearchUnavailable)
	}
	return string(body), nil
}

func emptySearchArguments(args json.RawMessage) bool {
	var fields map[string]json.RawMessage
	return len(args) <= 1024 && travelrun.DecodeObject(string(args), &fields) == nil && len(fields) == 0
}

func contextKind(err error) errkind.Kind {
	if err == context.DeadlineExceeded {
		return errkind.Timeout
	}
	return errkind.Canceled
}

// Validate accepts only an action backed by this run's normalized query and
// successful receipt. It never accepts a price or cancellation policy from the model.
func Validate(result travelrun.Result, now time.Time) (Outcome, error) {
	return validate(result, now, nil)
}

// ValidateBound verifies the receipt against the host's saved query rather than
// trusting model-supplied arguments as the source of query conditions.
func ValidateBound(result travelrun.Result, now time.Time, query SearchQuery) (Outcome, error) {
	if query.validate(now) != nil {
		return Outcome{}, invalidCandidate("宿主绑定查询已失效")
	}
	return validate(result, now, &query)
}

func validate(result travelrun.Result, now time.Time, bound *SearchQuery) (Outcome, error) {
	var candidate Candidate
	if len(result.Candidate) > 1024 || travelrun.DecodeObject(result.Candidate, &candidate) != nil {
		return Outcome{}, invalidCandidate("不是预期的候选 JSON")
	}
	switch candidate.Kind {
	case "clarify":
		if bound != nil {
			return Outcome{}, invalidCandidate("绑定查询不能由推荐阶段补问")
		}
		if candidate.SearchRef != "" || candidate.OfferID != "" || len(candidate.Missing) == 0 || len(result.Receipts) != 0 {
			return Outcome{}, invalidCandidate("补问与查询结果冲突或没有缺项")
		}
		seen := map[string]bool{}
		for _, name := range candidate.Missing {
			if seen[name] || !slices.Contains(missingFields, name) {
				return Outcome{}, invalidCandidate("补问字段无效")
			}
			seen[name] = true
		}
		return Outcome{Kind: candidate.Kind, Missing: candidate.Missing}, nil
	case "unavailable":
		if candidate.SearchRef != "" || candidate.OfferID != "" || len(candidate.Missing) != 0 {
			return Outcome{}, invalidCandidate("查询失败结果不应包含报价或补问")
		}
		return Outcome{}, ErrSearchUnavailable
	case "recommend", "no_offers":
		if !textOK(candidate.SearchRef, 100) || len(candidate.Missing) > 0 ||
			(candidate.Kind == "recommend" && !textOK(candidate.OfferID, 100)) ||
			(candidate.Kind == "no_offers" && candidate.OfferID != "") {
			return Outcome{}, invalidCandidate("缺少搜索引用或候选字段冲突")
		}
	default:
		return Outcome{}, invalidCandidate("未知候选类型")
	}

	var matched *SearchReceipt
	for _, r := range result.Receipts {
		if r.Name != SearchTool {
			continue
		}
		var receipt SearchReceipt
		if err := travelrun.DecodeObject(r.Output, &receipt); err != nil || receipt.Ref != candidate.SearchRef {
			continue
		}
		var query SearchQuery
		var validArgs bool
		if bound != nil {
			query, validArgs = *bound, emptySearchArguments(r.Arguments)
		} else {
			validArgs = travelrun.DecodeObject(string(r.Arguments), &query) == nil
		}
		if matched != nil || receipt.Offers == nil || !strings.HasPrefix(receipt.Ref, "search_") ||
			!validArgs || receipt.Query != query || query.validate(now) != nil {
			return Outcome{}, invalidCandidate("回执与原查询不一致")
		}
		matched = &receipt
	}
	if matched == nil {
		if candidate.Kind == "no_offers" {
			return Outcome{}, ErrSearchUnavailable
		}
		return Outcome{}, invalidCandidate("当前运行没有该成功回执")
	}
	out := Outcome{Kind: candidate.Kind, Query: &matched.Query, Partial: !matched.Complete}
	if candidate.Kind == "no_offers" {
		if !matched.Complete || len(matched.Offers) != 0 {
			return Outcome{}, ErrSearchUnavailable
		}
		return out, nil
	}
	for _, o := range matched.Offers {
		if o.ID == candidate.OfferID && o.matches(matched.Query, now) {
			out.Offer = &o
			return out, nil
		}
	}
	return Outcome{}, invalidCandidate("报价不在该查询内、已过期或不满足查询约束")
}
