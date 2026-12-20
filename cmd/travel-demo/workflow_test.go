//go:build darwin || linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/travel/workflowrecord"
	"github.com/caogenwang/go-tiny-claw/internal/travel/workflowstore"
)

func TestWorkflowCLI(t *testing.T) {
	for _, flow := range []string{"hotel", "expense"} {
		t.Run(flow, func(t *testing.T) {
			for _, lose := range []bool{false, true} {
				dir := t.TempDir()
				if err := os.Chmod(dir, 0700); err != nil {
					t.Fatal(err)
				}
				call := func(action string, flags ...string) (workflowrecord.Meta, error) {
					t.Helper()
					var out, diag bytes.Buffer
					args := append([]string{"workflow", action, "-flow", flow, "-dir", dir}, flags...)
					err := execute(t.Context(), args, &out, &diag)
					var response struct {
						Mock     bool
						Meta     workflowrecord.Meta
						Snapshot json.RawMessage
					}
					if out.Len() != 0 {
						if e := json.Unmarshal(out.Bytes(), &response); e != nil || !response.Mock || len(response.Snapshot) == 0 {
							t.Fatalf("bad output: %s (%v)", &out, e)
						}
					} else if err == nil {
						t.Fatal("missing output")
					}
					return response.Meta, err
				}
				prepared, err := call("prepare")
				if err != nil || prepared.Status != workflowrecord.AwaitingConfirmation || prepared.Intent != nil {
					t.Fatalf("prepare: %+v %v", prepared, err)
				}
				ref := prepared.Ref
				id := []string{"-id", ref.ID}
				shown, err := call("show", id...)
				if err != nil || shown.Ref != ref {
					t.Fatalf("show: %+v %v", shown, err)
				}
				confirmArgs := []string{"-id", ref.ID, "-version", "1", "-snapshot", ref.Snapshot}
				confirmed, err := call("confirm", confirmArgs...)
				if err != nil || confirmed.Status != workflowrecord.Confirmed || confirmed.Intent == nil {
					t.Fatalf("confirm: %+v %v", confirmed, err)
				}
				again, err := call("confirm", confirmArgs...)
				if err != nil || again.Intent == nil || *again.Intent != *confirmed.Intent || len(again.Events) != len(confirmed.Events) {
					t.Fatalf("repeat confirm: %+v %v", again, err)
				}
				submitArgs := id
				if lose {
					submitArgs = append(submitArgs, "-lose-response")
				}
				done, err := call("submit", submitArgs...)
				if lose {
					if !errors.Is(err, errSendUnknown) || done.Status != workflowrecord.Unknown || done.Receipt != nil {
						t.Fatalf("lost: %+v %v", done, err)
					}
					if _, err := call("submit", id...); !errors.Is(err, errSendUnknown) {
						t.Fatalf("resubmit: %v", err)
					}
					done, err = call("reconcile", id...)
				}
				want := map[string]string{"hotel": "mock_booked", "expense": "mock_submitted"}[flow]
				if err != nil || done.Status != want || done.Receipt == nil || done.Receipt.Intent != *confirmed.Intent {
					t.Fatalf("finished: %+v %v", done, err)
				}
				again, err = call("submit", id...)
				if err != nil || again.Receipt == nil || *again.Receipt != *done.Receipt || len(again.Events) != len(done.Events) {
					t.Fatalf("repeat submit: %+v %v", again, err)
				}
			}
		})
	}
}

func TestWorkflowCannotPrepareUnverifiedOutcomes(t *testing.T) {
	c := workflowTestController(t)
	for _, tc := range []struct{ flow, scenario string }{
		{"hotel", "empty"}, {"hotel", "clarify"}, {"expense", "missing"}, {"expense", "ambiguous"},
	} {
		if s, err := c.run(t.Context(), workflowCommand{action: "prepare", flow: tc.flow, scenario: tc.scenario}); s != nil || !errors.Is(err, workflowrecord.ErrPayload) {
			t.Errorf("%s/%s prepared without verified result: %v %v", tc.flow, tc.scenario, s, err)
		}
	}
}

func workflowTestController(t *testing.T) workflowController {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	s, err := workflowstore.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return workflowController{store: s, actor: "uid:fixture", clock: time.Now}
}

func TestWorkflowConcurrentConfirmationAndSubmit(t *testing.T) {
	for _, flow := range []string{"hotel", "expense"} {
		t.Run(flow, func(t *testing.T) {
			c := workflowTestController(t)
			prepared, err := c.run(t.Context(), workflowCommand{action: "prepare", flow: flow})
			if err != nil {
				t.Fatal(err)
			}
			ref := prepared.Current().Ref
			upgraded, err := c.run(t.Context(), workflowCommand{action: "prepare", flow: flow, ref: ref})
			if err != nil || upgraded.Current().Ref.Version != 2 || upgraded.Current().Ref.Snapshot == ref.Snapshot || len(upgraded.Current().Events) != 2 {
				t.Fatalf("revision: %v %v", upgraded, err)
			}
			if _, err := c.run(t.Context(), workflowCommand{action: "confirm", flow: flow, ref: ref}); !errors.Is(err, workflowrecord.ErrVersion) {
				t.Fatalf("stale confirm: %v", err)
			}
			ref = upgraded.Current().Ref
			wrong := c
			wrong.actor = "uid:other"
			if _, err := wrong.run(t.Context(), workflowCommand{action: "confirm", flow: flow, ref: ref}); !errors.Is(err, workflowrecord.ErrActor) {
				t.Fatalf("wrong confirmer: %v", err)
			}
			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() {
					if _, err := c.run(t.Context(), workflowCommand{action: "confirm", flow: flow, ref: ref}); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			if _, err := c.run(t.Context(), workflowCommand{action: "prepare", flow: flow, ref: ref}); !errors.Is(err, workflowrecord.ErrState) {
				t.Fatalf("edit after confirm: %v", err)
			}
			var attempts atomic.Int32
			c.store = interceptedStore{c.store, func(key string) error {
				if strings.HasPrefix(key, "mock-ledger-") {
					attempts.Add(1)
				}
				return nil
			}}
			for range 8 {
				wg.Go(func() {
					if _, err := c.run(t.Context(), workflowCommand{action: "submit", flow: flow, ref: workflowrecord.Ref{ID: ref.ID}}); err != nil && !errors.Is(err, errSendUnknown) {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			if sent := attempts.Load(); sent != 1 {
				t.Fatalf("expected one downstream attempt, got %d", sent)
			}
			final, err := c.read(t.Context(), flow, ref.ID)
			if err != nil {
				t.Fatal(err)
			}
			m := final.Current()
			if m.Intent == nil || m.Receipt == nil || m.Receipt.Intent != *m.Intent || len(m.Events) != 5 {
				t.Fatalf("extra or missing transitions: %+v", m)
			}
		})
	}
}

type interceptedStore struct {
	workflowStorage
	beforeUpdate func(string) error
}

func (s interceptedStore) Update(ctx context.Context, key string, fn func(json.RawMessage) (any, error)) error {
	if err := s.beforeUpdate(key); err != nil {
		return err
	}
	return s.workflowStorage.Update(ctx, key, fn)
}

func TestWorkflowReconcilesAfterLocalReceiptWriteFails(t *testing.T) {
	for _, flow := range []string{"hotel", "expense"} {
		t.Run(flow, func(t *testing.T) {
			c := workflowTestController(t)
			prepared, err := c.run(t.Context(), workflowCommand{action: "prepare", flow: flow})
			if err != nil {
				t.Fatal(err)
			}
			ref := prepared.Current().Ref
			confirmed, err := c.run(t.Context(), workflowCommand{action: "confirm", flow: flow, ref: ref})
			if err != nil {
				t.Fatal(err)
			}
			key := stateKey(flow, ref.ID)
			writes := 0
			broken := c
			broken.store = interceptedStore{c.store, func(got string) error {
				if got == key {
					writes++
					if writes == 2 {
						return errors.New("simulated receipt write failure")
					}
				}
				return nil
			}}
			cmd := workflowCommand{action: "submit", flow: flow, ref: workflowrecord.Ref{ID: ref.ID}}
			if _, err := broken.run(t.Context(), cmd); !errors.Is(err, errSendUnknown) {
				t.Fatalf("expected ambiguous submission: %v", err)
			}
			var entry mockLedgerEntry
			if err := c.store.Read(t.Context(), ledgerKey(flow, confirmed.Current().Intent.ID), &entry); err != nil {
				t.Fatal(err)
			}
			cmd.action = "reconcile"
			finished, err := c.run(t.Context(), cmd)
			if err != nil || finished.Current().Receipt == nil || *finished.Current().Receipt != entry.Receipt {
				t.Fatalf("wrong receipt after lookup: %v %v", finished, err)
			}
		})
	}
}

func TestWorkflowFailureBeforeAndAfterWrite(t *testing.T) {
	c := workflowTestController(t)
	for _, flow := range []string{"hotel", "expense"} {
		t.Run(flow, func(t *testing.T) {
			prepared, err := c.run(t.Context(), workflowCommand{action: "prepare", flow: flow})
			if err != nil {
				t.Fatal(err)
			}
			ref := prepared.Current().Ref
			confirmed, err := c.run(t.Context(), workflowCommand{action: "confirm", flow: flow, ref: ref})
			if err != nil {
				t.Fatal(err)
			}
			intent := confirmed.Current().Intent
			businessKey, mockKey := stateKey(flow, ref.ID), ledgerKey(flow, intent.ID)
			fail := errors.New("simulated local write failure")
			broken := c
			broken.store = interceptedStore{c.store, func(key string) error {
				if key == businessKey {
					return fail
				}
				t.Fatalf("unexpected dispatch after failed marker: %s", key)
				return fail
			}}
			cmd := workflowCommand{action: "submit", flow: flow, ref: workflowrecord.Ref{ID: ref.ID}}
			if _, err := broken.run(t.Context(), cmd); !errors.Is(err, fail) {
				t.Fatalf("marker failure: %v", err)
			}
			var entry mockLedgerEntry
			if err := c.store.Read(t.Context(), mockKey, &entry); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("ledger created: %v", err)
			}
			broken.store = interceptedStore{c.store, func(key string) error {
				if key == mockKey {
					return fail
				}
				return nil
			}}
			if _, err := broken.run(t.Context(), cmd); !errors.Is(err, errSendUnknown) {
				t.Fatalf("not unknown: %v", err)
			}
			cmd.action = "reconcile"
			if s, err := c.run(t.Context(), cmd); !errors.Is(err, errSendUnknown) || s.Current().Status != workflowrecord.Unknown {
				t.Fatalf("missing lookup: %v %v", s, err)
			}
			if err := c.store.Update(t.Context(), mockKey, func(json.RawMessage) (any, error) {
				return mockLedgerEntry{Receipt: workflowrecord.Receipt{Intent: *intent, Number: "mock-fake"}, Payload: json.RawMessage(`{"wrong":true}`)}, nil
			}); err != nil {
				t.Fatal(err)
			}
			if s, err := c.run(t.Context(), cmd); !errors.Is(err, workflowrecord.ErrReceipt) || s.Current().Receipt != nil {
				t.Fatalf("false reconciliation: %v %v", s, err)
			}
		})
	}
}
