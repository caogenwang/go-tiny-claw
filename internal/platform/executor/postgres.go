package executor

import (
	"context"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// PostgresRepository borrows the DB/permit; the lifecycle owner keeps BOTH open
// until Executor.Close and all other platform work have actually joined.
// Queue claims delegate to the existing storage transaction. It does not start
// workers, reauthorize corpora, register/recover generations, or retry.
type PostgresRepository struct {
	db     *storage.DB
	permit *scheduler.Permit
}

var _ BusinessRepository = (*PostgresRepository)(nil)
var _ Queue = (*PostgresRepository)(nil)
var _ businessQueueExpiry = (*PostgresRepository)(nil)

func (r *PostgresRepository) ClaimNext(ctx context.Context, limits storage.ExecutionLimits) (*storage.ClaimedRun, error) {
	return r.db.ClaimNext(ctx, r.permit, limits)
}

// BusinessQueue opts the same worker into business claims without changing the
// default queue used by chat-only runtimes.
type BusinessQueue struct{ *PostgresRepository }

func (q BusinessQueue) ClaimNext(ctx context.Context, limits storage.ExecutionLimits) (*storage.ClaimedRun, error) {
	return q.db.ClaimNextWithBusiness(ctx, q.permit, limits)
}

func NewPostgresRepository(db *storage.DB, permit *scheduler.Permit) (*PostgresRepository, error) {
	if db == nil || permit == nil {
		return nil, ErrConfig
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := permit.Use(ctx, func(scheduler.Identity) error { return nil }); err != nil {
		return nil, err
	}
	return &PostgresRepository{db: db, permit: permit}, nil
}
func (r *PostgresRepository) ExecutionStatus(ctx context.Context, c storage.ClaimedRun) (string, error) {
	return r.db.ExecutionStatus(ctx, r.permit, c.Owner, c.SessionID, c.Binding)
}
func (r *PostgresRepository) OpenBound(ctx context.Context, c storage.ClaimedRun) (session.Store, error) {
	// Use only for this bounded open operation, NOT a whole-run lease. Append
	// itself is bound to the run; the probe continuously checks local authority.
	var store *storage.EventStore
	err := r.permit.Use(ctx, func(id scheduler.Identity) error {
		if c.Binding.DeploymentID != id.DeploymentID || c.Binding.InstanceID != id.InstanceID || c.Binding.Generation != id.Generation {
			return storage.ErrExecution
		}
		var err error
		store, err = r.db.OpenEventStore(ctx, c.Owner, c.SessionID, &c.Binding)
		return err
	})
	if store == nil {
		return nil, err
	} // Avoid a non-nil typed-nil Store interface.
	return store, err
}

// ReadClaimedEvidence is the bounded private read for business precomputation.
// The ordinary executor path does not call it or change its terminal protocol.
func (r *PostgresRepository) ReadClaimedEvidence(ctx context.Context, c storage.ClaimedRun) (storage.ClaimedEvidence, error) {
	return r.db.ReadClaimedEvidence(ctx, r.permit, c)
}

func (r *PostgresRepository) Finalize(ctx context.Context, c storage.ClaimedRun, evidence run.CompletionEvidence) (run.Snapshot, error) {
	return r.db.FinalizeRun(ctx, r.permit, c.Owner, c.SessionID, c.Binding, evidence)
}

func (r *PostgresRepository) FinalizeBusinessRun(ctx context.Context, c storage.ClaimedRun, evidence run.CompletionEvidence, endSeq int64, candidate *storage.BusinessCandidate) (run.Snapshot, error) {
	return r.db.FinalizeBusinessRun(ctx, r.permit, c, evidence, endSeq, candidate)
}

func (r *PostgresRepository) ReleaseBusinessAllocation(ctx context.Context, c storage.ClaimedRun) error {
	return r.db.ReleaseBusinessAllocation(ctx, r.permit, c)
}

func (r *PostgresRepository) ExpireBusinessQueue(ctx context.Context) error {
	return r.db.ExpireBusinessQueue(ctx, r.permit)
}
