package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"

	"github.com/caogenwang/go-tiny-claw/internal/travel/expense"
	"github.com/caogenwang/go-tiny-claw/internal/travel/hotel"
	travelrun "github.com/caogenwang/go-tiny-claw/internal/travel/run"
	"github.com/caogenwang/go-tiny-claw/internal/travel/workflowrecord"
)

// The Mock ledger commits separately from the business snapshot, like a remote
// service would. Only this CLI calls it; none of its operations are model tools.
type mockLedgerEntry struct {
	Receipt workflowrecord.Receipt `json:"receipt"`
	Payload json.RawMessage        `json:"payload"`
}

func ledgerKey(flow, intentID string) string { return "mock-ledger-" + flow + "-" + intentID }

func (c workflowController) send(ctx context.Context, flow string, s workflowState) (workflowrecord.Receipt, error) {
	intent := s.Current().Intent
	if !validIntent(s.Current()) {
		return workflowrecord.Receipt{}, workflowrecord.ErrReceipt
	}
	payload, err := json.Marshal(s.Payload())
	if err != nil {
		return workflowrecord.Receipt{}, err
	}
	entry := mockLedgerEntry{Receipt: workflowrecord.Receipt{Intent: *intent, Number: "mock-" + flow + "-" + rand.Text()}, Payload: payload}
	err = c.store.Update(ctx, ledgerKey(flow, intent.ID), func(raw json.RawMessage) (any, error) {
		if raw == nil {
			return entry, nil
		}
		if err := travelrun.DecodeObject(string(raw), &entry); err != nil {
			return nil, err
		}
		if !entry.matches(*intent, payload) {
			return nil, workflowrecord.ErrReceipt
		}
		return nil, nil
	})
	return entry.Receipt, err
}

func validIntent(meta *workflowrecord.Meta) bool {
	return meta.Intent != nil && meta.Intent.ID != "" && meta.Intent.Ref == meta.Ref
}

func (entry mockLedgerEntry) matches(intent workflowrecord.Intent, payload []byte) bool {
	return entry.Receipt.Intent == intent && entry.Receipt.Number != "" && bytes.Equal(entry.Payload, payload)
}

func (c workflowController) submit(ctx context.Context, cmd workflowCommand) (workflowState, error) {
	claimed := false
	state, err := c.update(ctx, cmd.flow, cmd.ref.ID, func(s workflowState) (bool, error) {
		if s.Current().Status == workflowrecord.Confirmed && !validIntent(s.Current()) {
			return false, workflowrecord.ErrReceipt
		}
		var err error
		claimed, err = s.Begin(c.actor, c.clock())
		return claimed, err
	})
	if err != nil {
		return nil, err // Never send when marking the write boundary failed.
	}
	if !claimed {
		if state.Current().Status == workflowrecord.Unknown {
			return state, errSendUnknown
		}
		return state, nil
	}
	receipt, err := c.send(ctx, cmd.flow, state)
	if err != nil || cmd.loseResponse {
		return state, errors.Join(errSendUnknown, err)
	}
	return c.finish(ctx, cmd, receipt)
}

func (c workflowController) reconcile(ctx context.Context, cmd workflowCommand) (workflowState, error) {
	state, err := c.read(ctx, cmd.flow, cmd.ref.ID)
	if err != nil {
		return nil, err
	}
	meta := state.Current()
	if meta.Status == hotel.MockBooked || meta.Status == expense.MockSubmitted {
		if !validIntent(meta) || meta.Receipt == nil || meta.Receipt.Intent != *meta.Intent || meta.Receipt.Number == "" {
			return nil, workflowrecord.ErrReceipt
		}
		return state, nil
	}
	if meta.Status != workflowrecord.Unknown || !validIntent(meta) {
		return nil, workflowrecord.ErrState
	}
	var entry mockLedgerEntry
	if err := c.store.Read(ctx, ledgerKey(cmd.flow, meta.Intent.ID), &entry); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return state, errSendUnknown
		}
		return state, errors.Join(errSendUnknown, err)
	}
	payload, err := json.Marshal(state.Payload())
	if err != nil || !entry.matches(*meta.Intent, payload) {
		return state, errors.Join(errSendUnknown, workflowrecord.ErrReceipt, err)
	}
	return c.finish(ctx, cmd, entry.Receipt)
}

func (c workflowController) finish(ctx context.Context, cmd workflowCommand, receipt workflowrecord.Receipt) (workflowState, error) {
	result, err := c.update(ctx, cmd.flow, cmd.ref.ID, func(s workflowState) (bool, error) {
		return s.Complete(c.actor, receipt, c.clock())
	})
	if err != nil {
		// The snapshot write could have committed even if sync/reporting failed.
		// Report uncertainty without emitting the stale in-memory snapshot.
		return nil, errors.Join(errSendUnknown, err)
	}
	return result, nil
}
