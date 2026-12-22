package storage

import (
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	platformrun "github.com/caogenwang/go-tiny-claw/internal/platform/run"
)

func TestBusinessSelectionIdentityAndBinding(t *testing.T) {
	p := auth.Principal{TenantID: "tenant", UserID: "user"}
	g := BusinessGrant{Capability: "receipt", ResourceKey: "case.1", GrantVersion: 1, ResourceVersion: "v1", PolicyVersion: "p1"}
	ref := g.Reference(p)
	if !businessGrantPart.MatchString(ref) || !g.MatchesBinding(g.Binding()) {
		t.Fatal("invalid selection representation")
	}
	for _, owner := range []auth.Principal{{TenantID: "other", UserID: p.UserID}, {TenantID: p.TenantID, UserID: "other"}} {
		if g.Reference(owner) == ref {
			t.Fatal("selection not scoped to owner")
		}
	}
	b := BusinessClaim{Stage: platformrun.BusinessRoute, Capability: g.Capability, CapabilityVersion: 1, SelectionRequested: true, Grant: g}
	c := BusinessCandidate{Kind: "routed", Capability: g.Capability, CapabilityVersion: 1, ChildPrompt: "read", Binding: g.Binding()}
	if err := validateBusinessCandidate(&b, &c); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*BusinessGrant){
		func(g *BusinessGrant) { g.ResourceKey = "case.2" },
		func(g *BusinessGrant) { g.Capability = "other" },
		func(g *BusinessGrant) { g.GrantVersion++ },
		func(g *BusinessGrant) { g.ResourceVersion = "v2" },
		func(g *BusinessGrant) { g.PolicyVersion = "p2" },
	} {
		other := g
		change(&other)
		c.Binding = other.Binding()
		if other.Reference(p) == ref || validateBusinessCandidate(&b, &c) == nil {
			t.Fatal("changed grant accepted")
		}
	}
}
