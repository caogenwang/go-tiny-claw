package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/executor"
	"github.com/caogenwang/go-tiny-claw/internal/platform/modelcall"
	platformrun "github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/travel/expense"
	"github.com/caogenwang/go-tiny-claw/internal/travel/hotel"
	travelrun "github.com/caogenwang/go-tiny-claw/internal/travel/run"
)

const (
	webHotelCapability  = "hotel"
	webHotelVersion     = 1
	webHotelChildPrompt = "按宿主绑定条件执行本次只读酒店查询。"
)

var webHotelZone = time.FixedZone("UTC+08:00", 8*60*60)

func newWebHotelBusiness() (*executor.BusinessConfig, error) {
	return webHotelBusinessWithClock(time.Now)
}

func webHotelBusinessWithClock(clock func() time.Time) (*executor.BusinessConfig, error) {
	return webTravelBusiness(clock, nil)
}

func webTravelBusiness(clock func() time.Time, grants grantReader) (*executor.BusinessConfig, error) {
	return (&webRuntimeConfig{BusinessMock: true}).travelBusiness(clock, grants)
}

func (c *webRuntimeConfig) travelBusiness(clock func() time.Time, grants grantReader) (*executor.BusinessConfig, error) {
	spec, err := c.businessModelSpec()
	if err != nil {
		return nil, err
	}
	return travelBusinessWithSpec(clock, grants, spec, c.BusinessLocalModel != nil)
}

func travelBusinessWithSpec(clock func() time.Time, grants grantReader, spec modelcall.Spec, checkHotelInput bool) (*executor.BusinessConfig, error) {
	return travelBusinessWithAdapters(clock, grants, spec, checkHotelInput)
}

func travelBusinessWithAdapters(clock func() time.Time, grants grantReader, spec modelcall.Spec, checkHotelInput bool, extra ...webBusinessAdapter) (*executor.BusinessConfig, error) {
	extra = slices.Clone(extra)
	now := func() time.Time { return clock().In(webHotelZone) }
	entries := []executor.BusinessRegistration{{
		Capability: executor.Capability{Name: webHotelCapability, Version: webHotelVersion},
		ToolNames:  []string{hotel.SearchTool},
		Factory: func(ctx context.Context, _ auth.Principal, binding json.RawMessage) (business.Business, error) {
			if err := ctx.Err(); err != nil {
				return business.Business{}, err
			}
			q, ok := webHotelQuery(binding)
			if !ok || !webHotelNormalized(q, now(), false) {
				return business.Business{}, hotel.ErrInput
			}
			// There is no external data source or resource selection at this version.
			return hotel.BoundBusiness(webHotelMockSource{now}, now, q)
		},
	}, expenseRegistration(grants)}
	for _, adapter := range extra {
		if adapter.route == nil || adapter.project == nil || adapter.registration.RequiresSelection {
			return nil, executor.ErrConfig
		}
		entries = append(entries, adapter.registration)
	}
	registry, err := executor.NewBusinessRegistry(entries)
	if err != nil {
		return nil, err
	}
	return &executor.BusinessConfig{
		Registry: registry,
		Main:     spec,
		RoutePrompt: business.PromptLayers{
			Role: "你是差旅意图提取器，只分类和提取条件。没有工具，也没有下单或支付权限。",
			Playbook: `仅当用户需要查询、推荐酒店，且没有混合其他业务、确认预订或其他写操作时，返回 {"kind":"hotel","input":{}} 并在 input 中填充明确提供的条件。只是补充条件、未表明业务类型时，用 kind="hotel_followup"；宿主只在已有受信酒店草稿时接受。笼统的「帮我订北京的酒店」只视为寻找酒店；「就订这个」或明确要求写操作时不路由。
字段仅限 city、area、check_in、check_out、guests、nightly_budget、free_cancel。city 只填城市名，area 只填商圈名，去掉「酒店」「附近」等后缀，例如「上海静安寺酒店」拆为 city="上海"、area="静安寺"。nightly_budget 只填以元为单位的数字字符串，不含单位，不换算成分。
日期原样保留单个日期表达（YYYY-MM-DD、今天、今晚、明天、后天、本周或下周带星期），不计算具体日期。人数用整数；free_cancel 用布尔值，仅在用户明确提出时填写。未提供的字段省略，不从历史或常识补全，不添加其他字段。
仅当用户明确要求只读预审报销单时返回 {"kind":"expense"}，不得提取或推测单据编号。
未知、混合、歧义无法提取、确认或执行写操作时返回 {"kind":"none"}。只输出一个 JSON 对象。`,
		},
		Verify: func(ctx context.Context, claim storage.ClaimedRun, evidence storage.ClaimedEvidence) (*storage.BusinessCandidate, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			result := verifyWebTravelBusiness(claim, evidence, now, checkHotelInput)
			if len(extra) != 0 {
				result = verifyAdditionalBusiness(extra, claim, evidence, result)
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return result, nil
		},
	}, nil
}

func verifyWebTravelBusiness(claim storage.ClaimedRun, evidence storage.ClaimedEvidence, now func() time.Time, checkHotelInput bool) *storage.BusinessCandidate {
	b := claim.Business
	if b == nil || !b.Authorized || !claim.Owner.Valid() || claim.BeforeSeq < 1 ||
		evidence.EndSeq <= claim.BeforeSeq || evidence.EndSeq-claim.BeforeSeq != int64(len(evidence.Events)) {
		return nil
	}
	result, err := travelrun.VerifyInterval(evidence.Events, claim.BeforeSeq, claim.Binding.RunID)
	if err != nil {
		return nil
	}
	versionMatches := b.Capability == webHotelCapability && b.CapabilityVersion == webHotelVersion
	switch b.Stage {
	case platformrun.BusinessRoute:
		if b.AcceptedAt.IsZero() || len(b.Binding) != 0 || len(result.Receipts) != 0 || !webHotelRouteWithoutTools(evidence.Events) {
			return nil
		}
		if c := resolveExpenseRoute(b, result.Candidate); c != nil && expenseRequest.MatchString(strings.TrimSpace(claim.Prompt)) {
			return c
		}
		if b.SelectionRequested {
			return nil
		}
		ref := b.AcceptedAt.In(webHotelZone)
		var prior *hotel.SearchQuery
		if len(b.Draft) != 0 {
			q, ok := webHotelQuery(b.Draft)
			if !versionMatches || !ok || !webHotelNormalized(q, ref, true) {
				return nil
			}
			prior = &q
		} else if b.Capability != "" || b.CapabilityVersion != 0 {
			return nil
		}
		candidate := resolveWebHotelRoute(result.Candidate, ref, prior)
		if checkHotelInput && candidate != nil {
			// Model extraction cannot authorize a search outside the supported
			// grammar or silently invent missing conditions. Never fall back.
			want := resolveWebHotelRoute(webHotelInputFromText(claim.Prompt), ref, prior)
			if want == nil || candidate.Kind != want.Kind || !bytes.Equal(candidate.Binding, want.Binding) || !bytes.Equal(candidate.Draft, want.Draft) {
				return nil
			}
		}
		return candidate
	case platformrun.BusinessReadOnly:
		q, ok := webHotelQuery(b.Binding)
		if b.Capability == expenseCapability {
			return projectExpenseResult(b, result)
		}
		if b.SelectionRequested {
			return nil
		}
		if !versionMatches || !ok || len(b.Draft) != 0 {
			return nil
		}
		verifiedAt := now()
		if !webHotelNormalized(q, verifiedAt, false) {
			return nil
		}
		return projectWebHotelResult(result, verifiedAt, q)
	default:
		return nil
	}
}

func webHotelRouteWithoutTools(events []session.Event) bool {
	for _, event := range events {
		switch event.Type {
		case session.TypeToolResult:
			return false
		case session.TypeAssistantMessage:
			var msg session.AssistantMessage
			if event.Decode(&msg) != nil || len(msg.ToolCalls) != 0 {
				return false
			}
		}
	}
	return true
}

func resolveWebHotelRoute(answer string, ref time.Time, prior *hotel.SearchQuery) *storage.BusinessCandidate {
	if len(answer) > 2304 {
		return nil
	}
	fields := webHotelObject([]byte(answer), "kind", "input")
	var kind string
	if len(fields) != 2 || json.Unmarshal(fields["kind"], &kind) != nil ||
		(kind != webHotelCapability && (kind != "hotel_followup" || prior == nil)) {
		return nil
	}
	input := fields["input"]
	if len(input) > 2048 || webHotelObject(input, "city", "area", "check_in", "check_out", "guests", "nightly_budget", "free_cancel") == nil {
		return nil
	}
	var draft hotel.SearchQuery
	if prior != nil {
		draft = *prior
	}
	resolved, err := hotel.ResolveInput(string(input), ref, draft)
	if err != nil {
		return nil
	}
	query, err := json.Marshal(resolved.Draft)
	if err != nil {
		return nil
	}
	result := storage.BusinessCandidate{Capability: webHotelCapability, CapabilityVersion: webHotelVersion}
	if len(resolved.Missing) == 0 {
		result.Kind, result.Binding, result.ChildPrompt = "routed", query, webHotelChildPrompt
	} else {
		result.Kind, result.Draft = "needs_input", query
		result.Data, err = json.Marshal(struct {
			Missing []string `json:"missing"`
		}{resolved.Missing})
		if err != nil {
			return nil
		}
	}
	return &result
}

func webHotelQuery(raw json.RawMessage) (hotel.SearchQuery, bool) {
	var q hotel.SearchQuery
	if len(raw) > 4096 || len(webHotelObject(raw, "city", "area", "check_in", "check_out", "guests", "nightly_budget_fen", "free_cancel")) != 7 || json.Unmarshal(raw, &q) != nil {
		return hotel.SearchQuery{}, false
	}
	return q, true
}

func webHotelNormalized(q hotel.SearchQuery, ref time.Time, draft bool) bool {
	if strings.TrimSpace(q.City) != q.City || strings.TrimSpace(q.Area) != q.Area {
		return false
	}
	resolved, err := hotel.ResolveInput(`{}`, ref, q)
	return err == nil && resolved.Draft == q && (len(resolved.Missing) != 0) == draft
}

func projectWebHotelResult(result travelrun.Result, now time.Time, q hotel.SearchQuery) *storage.BusinessCandidate {
	if len(result.Candidate) > 1024 {
		return nil
	}
	fields := webHotelObject([]byte(result.Candidate), "kind", "search_ref", "offer_id")
	var kind string
	if fields["search_ref"] == nil || json.Unmarshal(fields["kind"], &kind) != nil ||
		(kind != "recommend" && kind != "no_offers") || (kind == "recommend") != (fields["offer_id"] != nil) {
		return nil
	}
	for _, receipt := range result.Receipts {
		if !webHotelReceipt(receipt, q) {
			return nil
		}
	}
	outcome, err := hotel.ValidateBound(result, now, q)
	if err != nil {
		return nil
	}
	resultDTO := storage.BusinessCandidate{Capability: webHotelCapability, CapabilityVersion: webHotelVersion}
	switch outcome.Kind {
	case "recommend":
		o := outcome.Offer
		resultDTO.Preparation, err = json.Marshal(hotel.BookingSnapshot{Query: *outcome.Query, Offer: *o})
		if err != nil {
			return nil
		}
		resultDTO.Kind = "hotel_recommendation"
		dto := webHotelRecommendation{
			Mock: true, Hotel: o.Hotel, Room: o.Room, City: o.City, Area: o.Area, CheckIn: o.CheckIn, CheckOut: o.CheckOut,
			TotalFen: o.TotalFen, Currency: o.Currency, CancelTerms: o.CancelTerms, ExpiresAt: o.ExpiresAt, Partial: outcome.Partial,
		}
		if !o.FreeCancelUntil.IsZero() {
			dto.FreeCancelUntil = &o.FreeCancelUntil
		}
		resultDTO.Data, err = json.Marshal(dto)
		if err != nil {
			return nil
		}
	case "no_offers":
		resultDTO.Kind, resultDTO.Data = "hotel_no_offers", json.RawMessage(`{"mock":true}`)
	default:
		return nil
	}
	return &resultDTO
}

type webHotelRecommendation struct {
	Mock            bool       `json:"mock"`
	Hotel           string     `json:"hotel"`
	Room            string     `json:"room"`
	City            string     `json:"city"`
	Area            string     `json:"area"`
	CheckIn         string     `json:"check_in"`
	CheckOut        string     `json:"check_out"`
	TotalFen        int64      `json:"total_fen"`
	Currency        string     `json:"currency"`
	CancelTerms     string     `json:"cancel_terms"`
	FreeCancelUntil *time.Time `json:"free_cancel_until,omitempty"`
	ExpiresAt       time.Time  `json:"expires_at"`
	Partial         bool       `json:"partial"`
}

func webHotelReceipt(r travelrun.Receipt, binding hotel.SearchQuery) bool {
	if r.Name != hotel.SearchTool || len(r.Arguments) > 1024 || webHotelObject(r.Arguments) == nil || len(r.Output) > travelrun.MaxReceiptBytes {
		return false
	}
	fields := webHotelObject([]byte(r.Output), "search_ref", "query", "offers", "complete")
	if q, ok := webHotelQuery(fields["query"]); !ok || q != binding || len(fields) != 4 {
		return false
	}
	var offers []json.RawMessage
	if json.Unmarshal(fields["offers"], &offers) != nil || offers == nil {
		return false
	}
	seen := make(map[string]bool, len(offers))
	for _, offer := range offers {
		fields := webHotelObject(offer, "offer_id", "hotel", "room", "city", "area", "check_in", "check_out", "capacity", "total_fen", "currency", "free_cancel_until", "cancel_terms", "expires_at")
		var id string
		if (len(fields) != 13 && (len(fields) != 12 || fields["free_cancel_until"] != nil)) ||
			json.Unmarshal(fields["offer_id"], &id) != nil || id == "" || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

// Unlike struct decoding, this rejects duplicate and case-aliased keys. Each
// accepted nested object is checked separately at its own schema boundary.
func webHotelObject(raw []byte, allowed ...string) map[string]json.RawMessage {
	if !utf8.Valid(raw) {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if first, err := d.Token(); err != nil || first != json.Delim('{') {
		return nil
	}
	fields := make(map[string]json.RawMessage, len(allowed))
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok || !slices.Contains(allowed, name) || fields[name] != nil {
			return nil
		}
		var value json.RawMessage
		if d.Decode(&value) != nil || bytes.Equal(value, []byte("null")) {
			return nil
		}
		fields[name] = value
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') || d.Decode(new(json.RawMessage)) != io.EOF {
		return nil
	}
	return fields
}

// This closed synthetic catalog only speaks for Beijing/Guomao. It performs no
// I/O; unknown locations give partial empty results rather than claiming no rooms.
type webHotelMockSource struct{ now func() time.Time }

func (s webHotelMockSource) Search(ctx context.Context, q hotel.SearchQuery) (hotel.SearchResult, error) {
	if err := ctx.Err(); err != nil {
		return hotel.SearchResult{}, err
	}
	if q.City != "北京" || (q.Area != "" && q.Area != "国贸") {
		return hotel.SearchResult{}, nil
	}
	checkIn, err := time.ParseInLocation(time.DateOnly, q.CheckIn, webHotelZone)
	if err != nil {
		return hotel.SearchResult{}, hotel.ErrInput
	}
	checkOut, err := time.ParseInLocation(time.DateOnly, q.CheckOut, webHotelZone)
	if err != nil {
		return hotel.SearchResult{}, hotel.ErrInput
	}
	nights := int64(checkOut.Sub(checkIn) / (24 * time.Hour))
	cancel := checkIn.AddDate(0, 0, -1).Add(18 * time.Hour)
	expires := s.now().Add(time.Hour)
	return hotel.SearchResult{Complete: true, Offers: []hotel.Offer{{
		ID: "mock-guomao-twin", Hotel: "模拟国贸酒店", Room: "双床房", City: "北京", Area: "国贸",
		CheckIn: q.CheckIn, CheckOut: q.CheckOut, Capacity: 2, TotalFen: 49_000 * nights, Currency: "CNY",
		FreeCancelUntil: cancel, CancelTerms: "入住前一日 18:00（UTC+08:00）前免费取消", ExpiresAt: expires,
	}}}, nil
}

// webHotelMockBackend is a deterministic local model-boundary fixture. It does
// not generalize beyond the allowlisted grammar and never performs tool I/O.
// One token is one byte of the fixture's JSON request/reply; there is no other
// protocol or upstream tokenizer. Report those actual units to the model group.
// Keep the entire fixture request below the smallest stage allowance.
type webHotelMockBackend struct{}

func (webHotelMockBackend) InputUpperBound(ctx context.Context, messages []schema.Message, defs []schema.ToolDefinition) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if len(messages) > 64 || len(defs) > 2 {
		return 0, platformrun.ErrCallBound
	}
	for _, msg := range messages {
		if len(msg.Content) > 32<<10 || len(msg.ToolCalls) > 2 {
			return 0, platformrun.ErrCallBound
		}
		for _, call := range msg.ToolCalls {
			if len(call.Arguments) > 1024 {
				return 0, platformrun.ErrCallBound
			}
		}
	}
	body, err := json.Marshal(struct {
		Messages []schema.Message        `json:"messages"`
		Tools    []schema.ToolDefinition `json:"tools"`
	}{messages, defs})
	if err != nil || len(body) > 64<<10 {
		return 0, platformrun.ErrCallBound
	}
	return len(body), ctx.Err()
}

func (b webHotelMockBackend) GenerateBounded(ctx context.Context, messages []schema.Message, defs []schema.ToolDefinition, outputLimit int) (modelcall.Reply, error) {
	reply := modelcall.Reply{ResourcesClosed: true}
	input, err := b.InputUpperBound(ctx, messages, defs)
	if err != nil {
		return reply, err
	}
	msg := schema.Message{Role: schema.RoleAssistant}
	switch {
	case len(defs) == 0:
		msg.Content = `{"kind":"none"}`
		for i := len(messages) - 1; i >= 0; i-- {
			if messages[i].Role == schema.RoleUser && messages[i].ToolCallID == "" {
				msg.Content = webTravelMockRoute(messages[i].Content)
				break
			}
		}
	case len(defs) == 1 && defs[0].Name == hotel.SearchTool:
		msg = webHotelMockRead(messages)
	case expenseDefinitions(defs):
		msg = webExpenseMockRead(messages)
	default:
		return reply, modelcall.ErrConfig
	}
	// Enforce the fixture's output bound before returning any result. No hidden
	// retry or partial reply. Usage itself is local metadata, not model output.
	body, err := json.Marshal(msg)
	if err != nil {
		return reply, err
	}
	if len(body) > outputLimit {
		return reply, modelcall.ErrOutputLimit
	}
	if err := ctx.Err(); err != nil {
		return reply, err
	}
	msg.Usage = &schema.Usage{PromptTokens: input, CompletionTokens: len(body)}
	reply.Message, reply.UsageComplete = &msg, true
	return reply, nil
}

func expenseDefinitions(defs []schema.ToolDefinition) bool {
	return len(defs) == 2 && ((defs[0].Name == expense.MaterialsTool && defs[1].Name == expense.RulesTool) || (defs[1].Name == expense.MaterialsTool && defs[0].Name == expense.RulesTool))
}

func webHotelMockRead(messages []schema.Message) schema.Message {
	const callID = "web-hotel-mock-search"
	msg := schema.Message{Role: schema.RoleAssistant, Content: `{"kind":"unavailable"}`}
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.Role != schema.RoleUser {
			continue
		}
		if m.ToolCallID == callID {
			var r hotel.SearchReceipt
			if travelrun.DecodeObject(m.Content, &r) != nil || r.Ref == "" {
				return msg
			}
			candidate := hotel.Candidate{SearchRef: r.Ref}
			switch {
			case len(r.Offers) > 0:
				candidate.Kind, candidate.OfferID = "recommend", r.Offers[0].ID
			case r.Complete && r.Offers != nil:
				candidate.Kind = "no_offers"
			default:
				return msg
			}
			if body, err := json.Marshal(candidate); err == nil {
				msg.Content = string(body)
			}
			return msg
		}
		if m.ToolCallID == "" {
			if m.Content == webHotelChildPrompt {
				msg.Content = ""
				msg.ToolCalls = []schema.ToolCall{{ID: callID, Name: hotel.SearchTool, Arguments: json.RawMessage(`{}`)}}
			}
			return msg
		}
	}
	return msg
}

const webHotelDatePhrase = `(?:[0-9]{4}-[0-9]{2}-[0-9]{2}|(?:本周|这周|下周)[一二三四五六日天]|今天|今晚|明天|后天)`

var (
	webHotelDateSpan = regexp.MustCompile(`^(` + webHotelDatePhrase + `)(?:到|至|~|～)(` + webHotelDatePhrase + `|周[一二三四五六日天]|[一二三四五六日天])`)
	webHotelDateIn   = regexp.MustCompile(`^(?:入住(` + webHotelDatePhrase + `)|(` + webHotelDatePhrase + `)入住)`)
	webHotelDateOut  = regexp.MustCompile(`^(?:离店(` + webHotelDatePhrase + `)|(` + webHotelDatePhrase + `)(?:离店|退房))`)
	webHotelGuests   = regexp.MustCompile(`^([0-9]{1,2}|[一二两三四五六七八])(?:个人|人|位)`)
	webHotelBudget   = regexp.MustCompile(`^(?:每晚预算|每晚|预算每晚|预算|一晚)(?:不超过|最多)?\s*([0-9]{1,6}(?:\.[0-9]{1,2})?)\s*(?:元)?(?:以内|以下|封顶)?`)
	webHotelAffix    = regexp.MustCompile(`^(?:请帮我推荐|请帮我找|帮我推荐|帮我查询|帮我找|帮我订|想找|想住|想在|推荐|查询|找|在|的酒店|酒店推荐|酒店|谢谢)`)
	webHotelPlace    = regexp.MustCompile(`^(北京市|北京|上海市|上海|国贸)`)
)

// Consume the entire phrase or reject it. In particular, recognized hotel
// fragments do not hide a mixed/unknown clause or a booking confirmation.
func webHotelInputFromText(prompt string) string {
	const none = `{"kind":"none"}`
	if len(prompt) > storage.BusinessPromptBytes || !utf8.ValidString(prompt) || strings.ContainsFunc(prompt, unicode.IsControl) {
		return none
	}
	var fields = make(map[string]any, 7)
	set := func(key string, value any) bool {
		if _, exists := fields[key]; exists {
			return false
		}
		fields[key] = value
		return true
	}
	for rest := prompt; ; {
		rest = strings.TrimLeftFunc(rest, func(r rune) bool {
			return unicode.IsSpace(r) || strings.ContainsRune("，,、。！？!?；;：:", r)
		})
		if rest == "" {
			break
		}
		switch {
		case webHotelDateSpan.MatchString(rest):
			m := webHotelDateSpan.FindStringSubmatch(rest)
			end := m[2]
			if strings.HasPrefix(end, "周") || utf8.RuneCountInString(end) == 1 {
				if !strings.HasPrefix(m[1], "本周") && !strings.HasPrefix(m[1], "这周") && !strings.HasPrefix(m[1], "下周") {
					return none
				}
				end = m[1][:len("下周")] + strings.TrimPrefix(end, "周")
			}
			if !set("check_in", m[1]) || !set("check_out", end) {
				return none
			}
			rest = rest[len(m[0]):]
		case webHotelDateIn.MatchString(rest):
			m := webHotelDateIn.FindStringSubmatch(rest)
			if !set("check_in", m[1]+m[2]) {
				return none
			}
			rest = rest[len(m[0]):]
		case webHotelDateOut.MatchString(rest):
			m := webHotelDateOut.FindStringSubmatch(rest)
			if !set("check_out", m[1]+m[2]) {
				return none
			}
			rest = rest[len(m[0]):]
		case webHotelGuests.MatchString(rest):
			m := webHotelGuests.FindStringSubmatch(rest)
			count, err := strconv.Atoi(m[1])
			if err != nil {
				count = strings.Index("一二三四五六七八", strings.ReplaceAll(m[1], "两", "二"))/len("一") + 1
			}
			if !set("guests", count) {
				return none
			}
			rest = rest[len(m[0]):]
		case webHotelBudget.MatchString(rest):
			m := webHotelBudget.FindStringSubmatch(rest)
			if !set("nightly_budget", m[1]) {
				return none
			}
			rest = rest[len(m[0]):]
		case webHotelPlace.MatchString(rest):
			place := webHotelPlace.FindString(rest)
			key := "city"
			if place == "国贸" {
				key = "area"
			}
			if !set(key, strings.TrimSuffix(place, "市")) {
				return none
			}
			rest = rest[len(place):]
		default:
			if phrase, ok := strings.CutPrefix(rest, "不要求免费取消"); ok {
				if !set("free_cancel", false) {
					return none
				}
				rest = phrase
			} else if i := slices.IndexFunc(webHotelFreeCancelPhrases, func(phrase string) bool { return strings.HasPrefix(rest, phrase) }); i >= 0 {
				if !set("free_cancel", true) {
					return none
				}
				rest = rest[len(webHotelFreeCancelPhrases[i]):]
			} else if affix := webHotelAffix.FindString(rest); affix != "" {
				rest = rest[len(affix):]
			} else {
				return none
			}
		}
	}
	kind := webHotelCapability
	if !strings.Contains(prompt, "酒店") && !(fields["city"] != nil && fields["check_in"] != nil && fields["check_out"] != nil && fields["nightly_budget"] != nil) {
		if len(fields) == 0 {
			return none
		}
		kind = "hotel_followup"
	}
	body, err := json.Marshal(struct {
		Kind  string         `json:"kind"`
		Input map[string]any `json:"input"`
	}{kind, fields})
	if err != nil {
		return none
	}
	return string(body)
}

var webHotelFreeCancelPhrases = []string{"要求免费取消", "需要免费取消", "要能免费取消", "要免费取消", "可免费取消", "免费取消"}
