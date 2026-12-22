package main

import (
	"github.com/caogenwang/go-tiny-claw/internal/platform/executor"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	evidence "github.com/caogenwang/go-tiny-claw/internal/travel/run"
)

// A trusted adapter owns both its registered tools and its interpretation of
// committed evidence. The model never supplies a factory or capability version.
type webBusinessAdapter struct {
	registration executor.BusinessRegistration
	route        func(*storage.BusinessClaim, string, string) *storage.BusinessCandidate
	project      func(*storage.BusinessClaim, evidence.Result) *storage.BusinessCandidate
}

func verifyAdditionalBusiness(adapters []webBusinessAdapter, claim storage.ClaimedRun, ev storage.ClaimedEvidence, chosen *storage.BusinessCandidate) *storage.BusinessCandidate {
	b := claim.Business
	if b == nil || !b.Authorized || !claim.Owner.Valid() || claim.BeforeSeq < 1 || ev.EndSeq <= claim.BeforeSeq || ev.EndSeq-claim.BeforeSeq != int64(len(ev.Events)) {
		return nil
	}
	// Extensions cannot consume a selection or a draft from another flow.
	if b.SelectionRequested || len(b.Draft) != 0 || b.Grant != (storage.BusinessGrant{}) {
		return chosen
	}
	result, err := evidence.VerifyInterval(ev.Events, claim.BeforeSeq, claim.Binding.RunID)
	if err != nil {
		return nil
	}
	key := executor.Capability{Name: b.Capability, Version: b.CapabilityVersion}
	switch b.Stage {
	case run.BusinessRoute:
		if key != (executor.Capability{}) || b.AcceptedAt.IsZero() || len(b.Binding) != 0 || len(result.Receipts) != 0 || !webHotelRouteWithoutTools(ev.Events) {
			return nil
		}
	case run.BusinessReadOnly:
		if key.Name == "" || len(b.Draft) != 0 {
			return nil
		}
	default:
		return nil
	}
	for _, a := range adapters {
		k := a.registration.Capability
		if key != (executor.Capability{}) && key != k {
			continue
		}
		var c *storage.BusinessCandidate
		if b.Stage == run.BusinessRoute {
			c = a.route(b, claim.Prompt, result.Candidate)
		} else {
			c = a.project(b, result)
		}
		if c == nil {
			continue
		}
		// Never choose an ambiguous intent by registration order or delegate a
		// candidate under another adapter's authority.
		if chosen != nil || c.Capability != k.Name || c.CapabilityVersion != k.Version {
			return nil
		}
		chosen = c
	}
	return chosen
}
