package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	platformrun "github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
)

type webBusinessStore interface {
	ListBusinessGrants(context.Context, auth.Principal, string) ([]storage.BusinessGrant, error)
	CreateBusinessSession(context.Context, *scheduler.Permit, auth.Principal, string, string, string, string) (storage.SessionDTO, error)
	AcceptBusinessRun(context.Context, *scheduler.Permit, auth.Principal, string, string, string, string, string, string, storage.QueueLimits) (storage.AcceptedRun, error)
	GetRunDetail(context.Context, auth.Principal, string) (platformrun.Snapshot, *storage.BusinessResult, error)
}

type webBusinessService struct {
	db           webBusinessStore
	booking      webMockStore
	submission   webMockStore
	permit       *scheduler.Permit
	root, model  string
	enabled      bool
	limits       storage.QueueLimits
	notify, lost func()
}

func (s *webBusinessService) observe(err error) {
	if errors.Is(err, scheduler.ErrPermitLost) && s.lost != nil {
		s.lost()
	}
}

func (p *webPlatform) expenseCases(w http.ResponseWriter, r *http.Request, owner auth.Principal) {
	if p.business == nil || !p.business.enabled {
		unavailable(w)
		return
	}
	grants, err := p.business.db.ListBusinessGrants(r.Context(), owner, expenseCapability)
	if err != nil {
		unavailable(w)
		return
	}
	type item struct {
		Reference string `json:"selection_ref"`
		Label     string `json:"display_name"`
	}
	items := make([]item, 0, len(grants))
	for _, g := range grants {
		if _, label, ok := expenseFixture(g); ok {
			items = append(items, item{g.Reference(owner), label})
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(struct {
		Items []item `json:"items"`
	}{items})
}

// Called inside the ordinary authenticated, CSRF-checked and owner-bound
// handler. A disabled deployment never falls through to chat admission.
func (p *webPlatform) admitBusiness(w http.ResponseWriter, r *http.Request, owner auth.Principal, sid string, body platformBody) {
	s := p.business
	if s == nil || !s.enabled {
		unavailable(w)
		return
	}
	if sid == "" {
		item, err := s.db.CreateBusinessSession(r.Context(), s.permit, owner, body.key, body.conversation, s.root, s.model)
		s.observe(err)
		if err != nil {
			writeRunError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(item)
		return
	}
	a, err := s.db.AcceptBusinessRun(r.Context(), s.permit, owner, sid, body.key, body.prompt, body.selection, body.contextVersion, s.model, s.limits)
	s.observe(err)
	if err != nil {
		writeRunError(w, err)
		return
	}
	if !a.Replayed && s.notify != nil {
		s.notify()
	}
	writeAcceptedRun(w, a)
}
