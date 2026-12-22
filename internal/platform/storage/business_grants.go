package storage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// BusinessGrant is internal to the host. Only Reference crosses the HTTP boundary.
type BusinessGrant struct {
	Capability      string
	ResourceKey     string
	GrantVersion    int64
	ResourceVersion string
	PolicyVersion   string
}

// Binding is the exact private input for a selected read-only run in v1.
func (g BusinessGrant) Binding() json.RawMessage {
	if !g.valid() {
		return nil
	}
	data, _ := json.Marshal(g)
	return data
}

func (g BusinessGrant) MatchesBinding(data json.RawMessage) bool {
	return len(data) > 0 && bytes.Equal(data, g.Binding())
}

func (g BusinessGrant) Reference(p auth.Principal) string {
	fp := businessFingerprint(p.TenantID, p.UserID, g.Capability, g.ResourceKey, strconv.FormatInt(g.GrantVersion, 10), g.ResourceVersion, g.PolicyVersion)
	return g.Capability + "." + base64.RawURLEncoding.EncodeToString(fp[:])
}

func (d *DB) ListBusinessGrants(ctx context.Context, p auth.Principal, capability string) ([]BusinessGrant, error) {
	ctx, cancel := d.operation(ctx)
	defer cancel()
	return d.businessGrants(ctx, d.pool, p, capability, false)
}

type grantQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (d *DB) businessGrants(ctx context.Context, q grantQuerier, p auth.Principal, capability string, lock bool) ([]BusinessGrant, error) {
	if !p.Valid() || !businessNamespace.MatchString(capability) {
		return nil, ErrRunInput
	}
	query := `SELECT resource_key,grant_version,resource_version,policy_version FROM ` + d.schema + `.web_business_grants WHERE tenant_id=$1 AND user_id=$2 AND capability=$3 AND allowed ORDER BY resource_key LIMIT 64`
	if lock {
		query += " FOR SHARE"
	}
	rows, err := q.QueryContext(ctx, query, p.TenantID, p.UserID, capability)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var grants []BusinessGrant
	for rows.Next() {
		g := BusinessGrant{Capability: capability}
		if err := rows.Scan(&g.ResourceKey, &g.GrantVersion, &g.ResourceVersion, &g.PolicyVersion); err != nil {
			return nil, err
		}
		if !g.valid() {
			return nil, session.ErrCorrupt
		}
		grants = append(grants, g)
	}
	return grants, rows.Err()
}

func (d *DB) resolveSelection(ctx context.Context, tx *sql.Tx, p auth.Principal, ref string) (BusinessGrant, error) {
	name, digest, ok := strings.Cut(ref, ".")
	if !ok || !businessNamespace.MatchString(name) || len(digest) != 43 {
		return BusinessGrant{}, nil
	}
	grants, err := d.businessGrants(ctx, tx, p, name, true)
	if err != nil {
		return BusinessGrant{}, err
	}
	for _, g := range grants {
		if g.Reference(p) == ref {
			return g, nil
		}
	}
	return BusinessGrant{}, nil
}

func (d *DB) BusinessGrantCurrent(ctx context.Context, p auth.Principal, g BusinessGrant) (bool, error) {
	if !p.Valid() || !g.valid() {
		return false, ErrRunInput
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	var ok bool
	err := d.pool.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+d.schema+`.web_business_grants WHERE tenant_id=$1 AND user_id=$2 AND capability=$3 AND resource_key=$4 AND allowed AND grant_version=$5 AND resource_version=$6 AND policy_version=$7)`, p.TenantID, p.UserID, g.Capability, g.ResourceKey, g.GrantVersion, g.ResourceVersion, g.PolicyVersion).Scan(&ok)
	return ok, err
}
