package replay

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

func TestBusinessReplayOnlyShowsUserInputAndConfirmedRunEnd(t *testing.T) {
	const childID = "r_demo0002"
	rows := []Row{
		row(1, session.TypeSessionStart, `{"workdir":"private-path"}`),
		row(2, session.TypeUserMessage, `{"content":"北京两晚","private":"private-extra"}`),
		row(3, session.TypeAssistantMessage, `{"phase":"thinking","content":"private-thought"}`),
		row(4, session.TypeAssistantMessage, `{"phase":"action","content":"private-route"}`),
		row(5, session.TypeSessionEnd, `{"reason":"model_stopped","usage":{"prompt_tokens":98765}}`),
		row(6, session.TypeUserMessage, `{"content":"private-derived-prompt"}`),
		row(7, session.TypeTurnStart, `{"turn":1}`),
		row(8, session.TypeToolResult, `{"call_id":"private-call","name":"private-tool","output":"private-offers","is_error":false}`),
		row(9, session.TypeAssistantError, `{"error":"private-provider-error"}`),
		row(10, session.TypeAssistantMessage, `{"phase":"action","content":"private-result"}`),
		row(11, session.TypeTurnEnd, `{"turn":1,"reason":"model_stopped"}`),
		row(12, session.TypeSessionEnd, `{"reason":"model_stopped","usage":{"prompt_tokens":98765}}`),
	}
	for i := 1; i < 5; i++ {
		rows[i].BusinessStage = run.BusinessRoute
	}
	for i := 5; i < len(rows); i++ {
		rows[i].RunID = childID
		rows[i].BusinessStage = run.BusinessReadOnly
	}
	rows[4].Run = businessReplaySnapshot(rid, "1", "2", "5")
	child := businessReplaySnapshot(childID, "5", "6", "12")
	child.Status, child.Reason, child.FinishedAt = run.Running, nil, nil
	rows[11].Run = child

	first, wait, err := ScanBusiness(sid, 0, 12, 5, rows[:5])
	if err != nil || wait || first.NextSeq != "5" || !first.HasMore || len(first.Items) != 2 {
		t.Fatal(first, wait, err)
	}
	if first.Items[0].Seq != "2" || first.Items[0].Type != session.TypeUserMessage || wire(t, first.Items[0].Data) != `{"content":"北京两晚"}` || first.Items[1].Type != session.TypeSessionEnd {
		t.Fatal(first.Items)
	}
	// A whole page of hidden events advances the cursor without exposing them.
	hidden, wait, err := ScanBusiness(sid, 5, 12, 6, rows[5:11])
	if err != nil || wait || hidden.NextSeq != "11" || !hidden.HasMore || len(hidden.Items) != 0 {
		t.Fatal(hidden, wait, err)
	}
	barrier, wait, err := ScanBusiness(sid, 5, 12, 7, rows[5:])
	if err != nil || !wait || barrier.NextSeq != "11" || !barrier.HasMore || len(barrier.Items) != 0 {
		t.Fatal(barrier, wait, err)
	}
	rows[11].Run = businessReplaySnapshot(childID, "5", "6", "12")
	last, wait, err := ScanBusiness(sid, 11, 12, 7, rows[11:])
	if err != nil || wait || last.NextSeq != "12" || last.HasMore || len(last.Items) != 1 || last.Items[0].RunID != childID || last.Items[0].Type != session.TypeSessionEnd {
		t.Fatal(last, wait, err)
	}
	for _, p := range []Page{first, hidden, barrier, last} {
		if got := wire(t, p); strings.Contains(got, "private-") || strings.Contains(got, "98765") {
			t.Fatal("private replay content:", got)
		}
	}
}

func TestBusinessReplayRejectsMissingStageAndChatModeMismatch(t *testing.T) {
	first := row(2, session.TypeUserMessage, `{"content":"visible"}`)
	first.BusinessStage = run.BusinessRoute
	private := row(3, session.TypeAssistantMessage, `{"phase":"action","content":"must-not-leak"}`)
	for _, stage := range []run.BusinessStage{0, 255} {
		private.BusinessStage = stage
		p, wait, err := ScanBusiness(sid, 1, 3, 2, []Row{first, private})
		if !errors.Is(err, session.ErrCorrupt) || wait || p.NextSeq != "" || p.Items != nil {
			t.Fatal("ambiguous stage yielded a page", p, wait, err)
		}
	}
	if p, _, err := Scan(sid, 1, 2, 1, []Row{first}); !errors.Is(err, session.ErrCorrupt) || p.Items != nil {
		t.Fatal("chat scan accepted a business row", p, err)
	}
	start := row(1, session.TypeSessionStart, `{}`)
	start.BusinessStage = run.BusinessRoute
	if p, _, err := ScanBusiness(sid, 0, 1, 1, []Row{start}); !errors.Is(err, session.ErrCorrupt) || p.Items != nil {
		t.Fatal("session start incorrectly accepted Run metadata", p, err)
	}
}

func businessReplaySnapshot(id, before, start, end string) *run.Snapshot {
	now := time.Unix(100, 0)
	reason := "model_stopped"
	return &run.Snapshot{
		ID: id, SessionID: sid, Version: "4", Status: run.Succeeded, Reason: &reason, CreatedAt: now, StartedAt: &now, FinishedAt: &now,
		EventRange: run.EventRange{BeforeSeq: &before, StartSeq: &start, EndSeq: &end}, RecordedUsage: run.RecordedUsage{Completeness: "unknown"},
	}
}
