// Package scheduler contains single-instance coordination, not kernel semantics.
package scheduler

import (
	"context"
	"errors"
	"os"
	"regexp"
)

var (
	ErrAlreadyRunning  = errors.New("deployment already running")
	ErrUnknownExecutor = errors.New("previous executor identity cannot be confirmed")
	ErrPermitLost      = errors.New("single-instance permit unavailable")
)

var identifier = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func ValidIdentifier(id string) bool { return identifier.MatchString(id) }

// Identity is trusted platform metadata, never an HTTP request or kernel event.
// LockID/MachineID persist; InstanceID/Generation change on every acquisition.
type Identity struct {
	DeploymentID string
	MachineID    string
	LockID       string
	InstanceID   string
	Generation   string
}

// Permit must outlive every executor and cleanup operation. A database connection
// failure does NOT release this process-lifetime local lock. Never close it while
// a model/tool execution remains alive. Cross-host takeover is not supported.
type Permit struct {
	gate     chan struct{}
	file     *os.File
	identity Identity
	check    func() error
	closed   bool
	closeErr error
}

// Use keeps the permit from closing during a bounded platform operation. The
// callback must honor ctx and must not call Use or Close on this same permit.
func (p *Permit) Use(ctx context.Context, fn func(Identity) error) error {
	if p == nil || fn == nil {
		return ErrPermitLost
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.gate:
	}
	defer func() { p.gate <- struct{}{} }()
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.closed {
		return ErrPermitLost
	}
	if err := p.check(); err != nil {
		return errors.Join(ErrPermitLost, err)
	}
	if err := fn(p.identity); err != nil {
		return err
	}
	// Loss during a committed operation is reported as uncertainty, not an ACK.
	if err := p.check(); err != nil {
		return errors.Join(ErrPermitLost, err)
	}
	return nil
}

func (p *Permit) Close() error {
	if p == nil {
		return nil
	}
	<-p.gate
	defer func() { p.gate <- struct{}{} }()
	if !p.closed {
		p.closed = true
		p.closeErr = p.file.Close()
	}
	return p.closeErr
}
