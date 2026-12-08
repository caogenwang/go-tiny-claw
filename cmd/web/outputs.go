package main

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

// A slot covers DB authorization, disk reads AND the response flush. No waiter
// queue, no SQL connection or file descriptor held during a slow download.
const maxDownloads = 2

type outputAuthority interface {
	OutputAuthorization(context.Context, auth.Principal, string) (workspace.Journal, error)
}

type outputReader interface {
	ReadOutput(context.Context, auth.Principal, string, string, string) ([]byte, error)
}

type runOutputs struct {
	db      outputAuthority
	files   outputReader
	catalog *workspace.Catalog
	fault   func()
	mu      sync.Mutex
	active  [maxDownloads]string // At most one active download per tenant.
}

func (d *runOutputs) reserve(tenant string) (release func(), tenantFull bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	free := -1
	for i, owner := range d.active {
		if owner == tenant {
			return nil, true
		}
		if owner == "" {
			free = i
		}
	}
	if free < 0 {
		return nil, false
	}
	d.active[free] = tenant
	return func() {
		d.mu.Lock()
		d.active[free] = ""
		d.mu.Unlock()
	}, false
}

func (d *runOutputs) download(w http.ResponseWriter, r *http.Request, p auth.Principal, rid, name string) {
	if d == nil {
		unavailable(w)
		return
	}
	release, tenantFull := d.reserve(p.TenantID)
	if tenantFull {
		w.Header().Set("Retry-After", "1")
		writeAPIError(w, 429, "quota_exceeded", "租户下载名额已满，请稍后再试", nil)
		return
	}
	if release == nil {
		unavailable(w)
		return
	}
	defer release()
	ctx := r.Context()
	j, err := d.db.OutputAuthorization(ctx, p, rid)
	if err != nil {
		writeRunError(w, err)
		return
	}
	if err := currentGrant(d.catalog, p, j); err != nil {
		writeRunError(w, err)
		return
	}
	raw, err := d.files.ReadOutput(ctx, p, j.ID, rid, name)
	if errors.Is(err, workspace.ErrTraceUnconfirmed) {
		d.fault() // Close will observe the latched fault and retain pool/permit.
		writeAPIError(w, 500, "internal_error", "服务内部错误", err)
		return
	}
	if err != nil {
		writeRunError(w, err)
		return
	}
	// A grant may have changed while reading disk. Bytes already sent cannot
	// be revoked; never hold the catalog lock across client I/O.
	if err := currentGrant(d.catalog, p, j); err != nil {
		writeRunError(w, err)
		return
	}
	if err := ctx.Err(); err != nil {
		writeRunError(w, err)
		return
	}
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Now().Add(30 * time.Second)); err != nil {
		unavailable(w)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(http.StatusOK)
	// After headers, abort the transport rather than appending a JSON error or
	// allowing an incomplete body to look successful.
	if n, err := w.Write(raw); err != nil || n != len(raw) || rc.Flush() != nil {
		panic(http.ErrAbortHandler)
	}
	if err := rc.SetWriteDeadline(time.Time{}); err != nil {
		panic(http.ErrAbortHandler)
	}
}
