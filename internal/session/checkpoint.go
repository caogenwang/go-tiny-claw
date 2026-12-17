package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"unicode/utf8"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/skills"
)

const (
	TaskCheckpointVersion = 1
	maxCheckpointBytes    = 64 << 10
	maxCheckpointItems    = 64
	maxCheckpointText     = 8 << 10
)

// RunConfig is the effective kernel configuration, not a reusable capability.
// PromptSeq points to the exact composed prompt (including dynamic layers).
type RunConfig struct {
	Model         string        `json:"model"`
	Thinking      bool          `json:"thinking"`
	MaxTurns      int           `json:"max_turns"`
	MaxTokens     int           `json:"max_tokens"`
	MaxDurationNS int64         `json:"max_duration_ns"`
	Compact       CompactPolicy `json:"compact"`
}

// A reference identifies a source, never authority to read the artifact.
type CheckpointEvidence struct {
	EventSeq    int64  `json:"event_seq,omitempty"`
	ArtifactRef string `json:"artifact_ref,omitempty"`
}

type CheckpointFact struct {
	Text     string               `json:"text"`
	Evidence []CheckpointEvidence `json:"evidence"`
}

type TaskCheckpoint struct {
	Version     int              `json:"version"`
	RunID       string           `json:"run_id"`
	Goal        string           `json:"goal"`
	Constraints []string         `json:"constraints,omitempty"`
	Facts       []CheckpointFact `json:"facts,omitempty"`
	Assumptions []string         `json:"assumptions,omitempty"`
	Completed   []string         `json:"completed,omitempty"`
	Blocked     string           `json:"blocked,omitempty"`
	NextSteps   []string         `json:"next_steps,omitempty"`
}

// RequestSeq + Index is unique even when later turns reuse the same call ID.
// A result acknowledges the tool response, not a remote transaction commit.
type TaskOperation struct {
	Image         *schema.ImageReceipt `json:"image,omitempty"`
	RequestSeq    int64                `json:"request_seq"`
	Index         int                  `json:"index"`
	Name          string               `json:"name"`
	ResultSeq     int64                `json:"result_seq,omitempty"`
	Status        string               `json:"status"`
	EffectUnknown bool                 `json:"effect_unknown,omitempty"`
	ArtifactRef   string               `json:"artifact_ref,omitempty"`
}

// TaskState combines the last snapshot with ALL committed operations, including
// the tail after that snapshot. Never execute a pending or failed operation here.
type TaskState struct {
	Verification  *Verification    `json:"verification,omitempty"`
	RunID         string           `json:"run_id"`
	Started       bool             `json:"started"`
	Config        *RunConfig       `json:"config,omitempty"`
	PromptSeq     int64            `json:"prompt_seq,omitempty"`
	Skills        []skills.Binding `json:"skills,omitempty"`
	Inputs        []int64          `json:"inputs,omitempty"`
	Goal          string           `json:"goal,omitempty"`
	Checkpoint    *TaskCheckpoint  `json:"checkpoint,omitempty"`
	CheckpointSeq int64            `json:"checkpoint_seq,omitempty"`
	Operations    []TaskOperation  `json:"operations,omitempty"`
	Ended         bool             `json:"ended"`
	Reason        string           `json:"reason,omitempty"`
}

// NeedsReview also covers legacy logs and a terminal event written without
// all tool results. Neither is proof that an external side effect did not occur.
func (s TaskState) NeedsReview() bool {
	if s.Started && !s.Ended {
		return true
	}
	for _, op := range s.Operations {
		if op.Status == "unknown" || op.EffectUnknown {
			return true
		}
	}
	return false
}

type taskProjection struct {
	TaskState
	turn        int
	finalAction int64
	pending     map[string]int
	sources     map[int64]bool
	artifacts   map[string]bool
}

var runLabel = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$`)
var artifactName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*[.][a-zA-Z0-9]+$`)

func validArtifactRef(ref, runID string) bool {
	prefix := "artifact:" + runID + "/"
	return len(ref) <= 512 && len(ref) > len(prefix) && ref[:len(prefix)] == prefix && artifactName.MatchString(ref[len(prefix):])
}

func validateCheckpoint(c TaskCheckpoint) error {
	if c.Version != TaskCheckpointVersion {
		return fmt.Errorf("不支持的 checkpoint 版本 %d", c.Version)
	}
	if !runLabel.MatchString(c.RunID) {
		return errors.New("checkpoint run_id 非法")
	}
	for _, group := range [][]string{{c.Goal, c.Blocked}, c.Constraints, c.Assumptions, c.Completed, c.NextSteps} {
		if len(group) > maxCheckpointItems {
			return errors.New("checkpoint 条目过多")
		}
		for _, text := range group {
			if len(text) > maxCheckpointText || !utf8.ValidString(text) {
				return errors.New("checkpoint 文本超限或编码非法")
			}
		}
	}
	if len(c.Facts) > maxCheckpointItems {
		return errors.New("checkpoint 事实过多")
	}
	for _, f := range c.Facts {
		if f.Text == "" || len(f.Text) > maxCheckpointText || !utf8.ValidString(f.Text) || len(f.Evidence) == 0 || len(f.Evidence) > maxCheckpointItems {
			return errors.New("checkpoint fact 缺少文本或证据")
		}
		for _, e := range f.Evidence {
			if e.EventSeq < 0 || (e.EventSeq == 0) == (e.ArtifactRef == "") || e.ArtifactRef != "" && !validArtifactRef(e.ArtifactRef, c.RunID) {
				return errors.New("checkpoint evidence 引用非法")
			}
		}
	}
	encoded, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if len(encoded) > maxCheckpointBytes {
		return errors.New("checkpoint 总大小超限")
	}
	return nil
}

func (p *taskProjection) check(end TurnEnd) error {
	c := end.Checkpoint
	if err := validateCheckpoint(*c); err != nil {
		return err
	}
	if p.Ended || p.RunID != c.RunID || p.turn <= 0 || p.turn != end.Turn || !validTurnReason(end.Reason) {
		return errors.New("checkpoint 不属于当前开放的 Run 和轮次")
	}
	if err := end.checkVerification(); err != nil {
		return err
	}
	if v := end.Verification; v != nil {
		if v.ActionSeq != p.finalAction {
			return ErrCorrupt
		}
		if v.SourceSeq != 0 {
			valid := false
			for _, op := range p.Operations {
				if op.ResultSeq == v.SourceSeq && op.Name == "generate_image" && op.Status == "success" && op.Image != nil {
					valid = true
					break
				}
			}
			if !valid || v.Kind != "png" {
				return ErrCorrupt
			}
		}
	}
	if len(p.pending) > 0 {
		return errors.New("checkpoint 仍有未确认的工具结果")
	}
	for _, f := range c.Facts {
		for _, e := range f.Evidence {
			if e.EventSeq != 0 && !p.sources[e.EventSeq] {
				return errors.New("checkpoint 来源不是本次任务已提交的用户输入或成功工具结果")
			}
			if e.ArtifactRef != "" && !p.artifacts[e.ArtifactRef] {
				return errors.New("checkpoint 产物没有本次任务的存储回执")
			}
		}
	}
	return nil
}

// reduceTask scans a contiguous prefix once. New runs (including zero-turn
// exits) must never inherit the previous run's checkpoint or source index.
func reduceTask(events []Event) (taskProjection, error) {
	var p taskProjection
	var prompt int64
	for i, ev := range events {
		if ev.Seq != int64(i)+1 {
			return taskProjection{}, ErrCorrupt
		}
		switch ev.Type {
		case TypeSystemPrompt:
			prompt = ev.Seq
		case TypeTurnStart:
			var start TurnStart
			if err := ev.Decode(&start); err != nil {
				return taskProjection{}, err
			}
			// Legacy logs can have neither run_start nor run_id. A turn is still
			// evidence of a started task, even between turn/end and session/end.
			if start.RunStart && p.Started && !p.Ended {
				return taskProjection{}, ErrCorrupt
			}
			if start.RunStart || !p.Started || p.Ended {
				p = taskProjection{
					TaskState: TaskState{Started: true, RunID: start.RunID, PromptSeq: prompt, Config: start.Config, Skills: start.Skills},
					pending:   make(map[string]int),
					sources:   make(map[int64]bool),
					artifacts: make(map[string]bool),
				}
			}
			if p.turn != 0 || len(p.pending) > 0 || start.Turn <= 0 {
				return taskProjection{}, ErrCorrupt
			}
			p.turn = start.Turn
			p.finalAction = 0
		case TypeSessionEnd:
			var end SessionEnd
			if err := ev.Decode(&end); err != nil {
				return taskProjection{}, err
			}
			if !validSessionReason(end.Reason) {
				return taskProjection{}, ErrCorrupt
			}
			if p.Ended || end.Run != nil && end.Run.ID != p.RunID {
				if p.Started && !p.Ended {
					return taskProjection{}, ErrCorrupt
				}
				p = taskProjection{}
				if end.Run != nil {
					p.RunID = end.Run.ID
				}
			}
			p.Ended, p.Reason, p.turn = true, end.Reason, 0
		case TypeTurnEnd:
			var end TurnEnd
			if err := ev.Decode(&end); err != nil {
				return taskProjection{}, err
			}
			if end.Verification != nil {
				if end.Checkpoint == nil || end.Verification.ActionSeq != ev.Seq-1 {
					return taskProjection{}, ErrCorrupt
				}
				p.Verification = end.Verification
			}
			if end.Checkpoint != nil {
				if err := p.check(end); err != nil {
					return taskProjection{}, fmt.Errorf("第 %d 条事件：%w", ev.Seq, err)
				}
				p.Checkpoint, p.CheckpointSeq = end.Checkpoint, ev.Seq
			}
			p.turn = 0
		default:
			if p.turn > 0 && !p.Ended {
				if err := p.observe(ev); err != nil {
					return taskProjection{}, err
				}
			}
		}
	}
	return p, nil
}

func (p *taskProjection) observe(ev Event) error {
	switch ev.Type {
	case TypeUserMessage:
		var m UserMessage
		if err := ev.Decode(&m); err != nil {
			return err
		}
		if len(p.Inputs) == 0 {
			p.Goal = m.Content
		}
		p.Inputs = append(p.Inputs, ev.Seq)
		p.sources[ev.Seq] = true
	case TypeAssistantMessage:
		var m AssistantMessage
		if err := ev.Decode(&m); err != nil {
			return err
		}
		if len(p.pending) > 0 {
			return ErrCorrupt
		}
		p.finalAction = 0
		if m.Phase == PhaseAction && len(m.ToolCalls) == 0 {
			p.finalAction = ev.Seq
		}
		for i, c := range m.ToolCalls {
			if _, dup := p.pending[c.ID]; dup {
				return ErrCorrupt
			}
			p.pending[c.ID] = len(p.Operations)
			p.Operations = append(p.Operations, TaskOperation{RequestSeq: ev.Seq, Index: i, Name: c.Name, Status: "unknown"})
		}
	case TypeToolResult:
		var r ToolResult
		if err := ev.Decode(&r); err != nil {
			return err
		}
		i, ok := p.pending[r.CallID]
		if !ok || p.Operations[i].Name != r.Name {
			return ErrCorrupt
		}
		delete(p.pending, r.CallID)
		op := &p.Operations[i]
		op.ResultSeq = ev.Seq
		op.Image = r.Image
		if !r.IsError && r.ErrorKind == "" {
			op.Status = "success"
			p.sources[ev.Seq] = true
			p.Skills = append(p.Skills, r.Skills...)
		} else {
			// No dispatch evidence in legacy logs: do not infer a rollback.
			op.Status = "failed"
			op.EffectUnknown = true
			if obs := r.Observation; obs != nil {
				switch obs.Status {
				case "not_executed", "denied", "timeout", "canceled":
					op.Status = obs.Status
				}
				if obs.EffectUnknown != nil {
					op.EffectUnknown = *obs.EffectUnknown
				}
			}
		}
		if validArtifactRef(r.ArtifactRef, p.RunID) {
			op.ArtifactRef = r.ArtifactRef
			if op.Status == "success" {
				p.artifacts[r.ArtifactRef] = true
			}
		}
	}
	return nil
}

func DeriveTaskState(events []Event) (TaskState, error) {
	p, err := reduceTask(events)
	return p.TaskState, err
}

func DeriveTaskCheckpoint(events []Event) (TaskCheckpoint, bool, error) {
	state, err := DeriveTaskState(events)
	if err != nil || state.Checkpoint == nil {
		return TaskCheckpoint{}, false, err
	}
	return *state.Checkpoint, true, nil
}

// Never promote model prose, summaries, or a successful tool response into a
// claim about the outside world. Detailed and older operations stay in the log.
func (p *taskProjection) snapshot(reason string) TaskCheckpoint {
	c := TaskCheckpoint{Version: TaskCheckpointVersion, RunID: p.RunID, Goal: p.Goal}
	if len(c.Goal) > 2048 {
		c.Goal = fmt.Sprintf("目标见用户输入事件 #%d", p.Inputs[0])
	}
	if p.Checkpoint != nil {
		c = *p.Checkpoint
		c.Facts = append([]CheckpointFact(nil), c.Facts...)
	}
	for _, op := range p.Operations {
		if op.ResultSeq <= p.CheckpointSeq || op.Status != "success" {
			continue
		}
		f := CheckpointFact{Text: "工具返回成功，实际效果待核实", Evidence: []CheckpointEvidence{{EventSeq: op.ResultSeq}}}
		if op.ArtifactRef != "" {
			f.Evidence = append(f.Evidence, CheckpointEvidence{ArtifactRef: op.ArtifactRef})
		}
		if len(c.Facts) == maxCheckpointItems {
			c.Facts = c.Facts[1:]
		}
		c.Facts = append(c.Facts, f)
	}
	c.Blocked = ""
	if reason == ReasonError || reason == ReasonBudget {
		c.Blocked = reason
	}
	c.NextSteps = []string{"按事件来源核实工具效果与目标；不要自动重放调用"}
	return c
}

// AppendTurnCheckpoint records a caller-verified snapshot. Sources are checked
// against the same committed prefix as the append; no retry on ambiguous ACK.
func (s *Session) AppendTurnCheckpoint(turn int, reason string, c TaskCheckpoint) error {
	return s.recordCheckpoint(turn, reason, &c, nil)
}

func (s *Session) CheckpointTurn(turn int, reason string) error {
	return s.recordCheckpoint(turn, reason, nil, nil)
}

// CheckpointVerification commits against the exact prefix examined outside the writer lock.
func (s *Session) CheckpointVerification(turn int, reason string, v Verification) error {
	return s.recordCheckpoint(turn, reason, nil, &v)
}

func (s *Session) recordCheckpoint(turn int, reason string, c *TaskCheckpoint, v *Verification) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.appendErr != nil {
		return s.appendErr
	}
	ctx := context.Background()
	if err := s.syncLocked(ctx); err != nil {
		s.appendErr = err
		return err
	}
	events, err := s.eventsLocked(ctx)
	if err != nil {
		s.appendErr = err
		return err
	}
	if v != nil && v.ActionSeq != s.seq {
		s.appendErr = ErrConflict
		return ErrConflict
	}
	p, err := reduceTask(events)
	if err != nil {
		return err
	}
	if c == nil {
		auto := p.snapshot(reason)
		c = &auto
	}
	end := TurnEnd{Turn: turn, Reason: reason, Checkpoint: c, Verification: v}
	if err := p.check(end); err != nil {
		return err
	}
	prefix := s.seq
	return s.appendAtLocked(TypeTurnEnd, end, &prefix)
}
