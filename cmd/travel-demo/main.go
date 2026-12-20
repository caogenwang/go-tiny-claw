// travel-demo demonstrates travel flows with synthetic data.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/travel/hotel"
	travelrun "github.com/caogenwang/go-tiny-claw/internal/travel/run"
)

const demoPrompt = "2027-01-12 到 2027-01-14 在北京国贸住，两位入住，平均每晚 600 元以内，要能免费取消。"
const clarifyPrompt = "2027-01-12 到 2027-01-14 在北京国贸住，平均每晚 600 元以内，要能免费取消。"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := execute(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func execute(ctx context.Context, args []string, out, diagnostics io.Writer) error {
	if len(args) > 0 && args[0] == "workflow" {
		return executeWorkflow(ctx, args[1:], out, diagnostics)
	}
	fs := flag.NewFlagSet("travel-demo", flag.ContinueOnError)
	fs.SetOutput(diagnostics)
	fs.Usage = func() {
		fmt.Fprintln(diagnostics, "用法：travel-demo [只读参数] 或 travel-demo workflow <操作> [参数]")
		fs.PrintDefaults()
	}
	flow := fs.String("flow", "hotel", "只读业务：hotel 或 expense")
	scenario := fs.String("scenario", "", "酒店：recommend（默认）、clarify、empty、partial、unavailable；报销：draft（默认）、missing、ambiguous、materials-unavailable、rules-unavailable、model-error")
	model := fs.String("model", "", "可选：本地 LM Studio 模型 ID（默认用离线脚本）")
	prompt := fs.String("prompt", "", "本地模型使用的自定义提示；离线脚本使用固定场景")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || (*flow != "hotel" && *flow != "expense") {
		return errors.New("仅支持 -flow hotel 或 -flow expense，不接收位置参数")
	}
	if len(*prompt) > 4096 || (*model == "" && *prompt != "") {
		return errors.New("自定义提示仅用于本地模型，并且不能超过 4096 字节")
	}
	if *flow == "expense" {
		return executeExpense(ctx, *scenario, *model, *prompt, out)
	}
	if *scenario == "" {
		*scenario = "recommend"
	}
	switch *scenario {
	case "recommend", "clarify", "empty", "partial", "unavailable":
	default:
		return errors.New("未知酒店模拟场景")
	}
	q := hotel.SearchQuery{City: "北京", Area: "国贸", CheckIn: "2027-01-12", CheckOut: "2027-01-14", Guests: 2, NightlyBudgetFen: 60_000, FreeCancel: true}
	now := time.Date(2027, 1, 5, 9, 0, 0, 0, time.FixedZone("UTC+08:00", 8*3600))
	clock := func() time.Time { return now }
	var p provider.LLMProvider
	if *model == "" {
		p = &hotelScript{query: q, clarify: *scenario == "clarify"}
		*model = "travel-scripted"
	} else {
		p = provider.NewOpenAICompatibleProvider("http://127.0.0.1:1234/v1", "", *model)
	}
	if *prompt == "" {
		*prompt = demoPrompt
		if *scenario == "clarify" {
			*prompt = clarifyPrompt
		}
	}
	source := mockHotelSource{scenario: *scenario, now: now}
	res, err := travelrun.Execute(ctx, hotel.Business(source, clock), p, *model, *prompt, "kind")
	if err != nil {
		return err
	}
	result, err := hotel.Validate(res, clock())
	if err != nil {
		return err
	}
	return writeOutcome(out, struct {
		Mock bool `json:"mock"`
		hotel.Outcome
	}{true, result})
}

func writeOutcome(out io.Writer, outcome any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(outcome)
}
