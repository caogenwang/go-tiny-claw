package main

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/eventstream"
	"github.com/caogenwang/go-tiny-claw/internal/platform/executor"
	"github.com/caogenwang/go-tiny-claw/internal/platform/modelcall"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
)

var errWebClosureUnconfirmed = errors.New("Web lifecycle resource confirmation lost")

type runtimeWorker interface {
	Done() <-chan struct{}
	Close() error
}
type runtimeManager interface{ Join() error }

// The lifecycle owns pool/permit, not Executor or PostgresRepository. Abstract
// closers are private test seams; production assigns only the real components.
type webRuntime struct {
	ctx                 context.Context
	cancel              context.CancelFunc
	worker              runtimeWorker
	execution           io.Closer
	slots               *scheduler.CallSlots
	trace               io.Closer
	manager             runtimeManager
	pool                io.Closer
	permit              io.Closer
	db                  *storage.DB
	runs                runService // Borrows db/permit; never closes them.
	business            *webBusinessService
	outputs             *runOutputs
	sessions            sessionService // Borrows db/permit/Manager; never closes them.
	workspaces          *workspace.Manager
	catalog             *workspace.Catalog
	history             *historyReader
	previews            replyPreviews
	replay              *eventstream.Hub
	replayListenerDone  chan struct{}
	archiveDone         chan struct{}
	watchDone           chan struct{}
	stopOnce, closeOnce sync.Once
	gate                sync.Mutex
	accepting           bool
	requests            sync.WaitGroup
	closeErr            error
	retained            bool // Never a claim that a failed permit.Close still holds its lock.
}

func (r *webRuntime) BeginHTTP() bool {
	r.gate.Lock()
	defer r.gate.Unlock()
	if !r.accepting || r.ctx.Err() != nil {
		return false
	}
	if r.worker != nil {
		select {
		case <-r.worker.Done():
			return false // No scheduling window while the watcher wakes.
		default:
		}
	}
	r.requests.Add(1)
	return true
}
func (r *webRuntime) EndHTTP()              { r.requests.Done() }
func (r *webRuntime) Done() <-chan struct{} { return r.ctx.Done() }

func (r *webRuntime) Stop() {
	r.stopOnce.Do(func() {
		r.gate.Lock()
		r.accepting = false
		r.gate.Unlock()
		r.cancel()
		if r.replay != nil {
			r.replay.Close() // Wake any pending pulls before joining HTTP.
		}
		if r.slots != nil {
			r.slots.Close() // Does NOT release active leases.
		}
	})
}

// Close is unbounded actual join, not a timed cancellation ACK. Call it only
// after stopping HTTP sockets; a timeout there still requires request join here.
// Errors lock in retention: no retry, no pool/permit release on uncertainty.
func (r *webRuntime) Close(prior error) error {
	r.closeOnce.Do(func() {
		r.Stop()
		if r.watchDone != nil {
			<-r.watchDone
		}
		r.requests.Wait()
		if r.archiveDone != nil {
			<-r.archiveDone
		}
		if r.replayListenerDone != nil {
			<-r.replayListenerDone
		}
		if r.replay != nil {
			<-r.replay.Close()
		}
		err := prior
		if r.worker != nil {
			err = errors.Join(err, r.worker.Close())
		} else if r.execution != nil {
			err = errors.Join(err, r.execution.Close())
		}
		if r.slots != nil {
			err = errors.Join(err, r.slots.Close())
			state := r.slots.State()
			if state.Active != 0 || state.Waiting != 0 {
				err = errors.Join(err, errWebClosureUnconfirmed)
			}
		}
		if r.trace != nil {
			err = errors.Join(err, r.trace.Close())
		}
		if r.manager != nil {
			err = errors.Join(err, r.manager.Join())
		}
		if err != nil {
			r.retained = r.permit != nil || r.pool != nil
			r.closeErr = errors.Join(errWebClosureUnconfirmed, err)
			return
		}
		if r.pool != nil {
			if err := r.pool.Close(); err != nil {
				r.retained = true
				r.closeErr = errors.Join(errWebClosureUnconfirmed, err)
				return // Pool failure must not allow a new permit holder.
			}
		}
		if r.permit != nil {
			if err := r.permit.Close(); err != nil {
				r.retained = true
				r.closeErr = errors.Join(errWebClosureUnconfirmed, err)
			}
		}
	})
	return r.closeErr
}

// bootWebRuntime does not start listening. Even an error transfers the partially
// assembled owner; the caller must Close/join it, and hold the process if retained.
func bootWebRuntime(ctx context.Context, cfg platformConfig, turns, tokens int, duration time.Duration) (*webRuntime, error) {
	if ctx == nil || ctx.Err() != nil || cfg.Runtime.validate() != nil || turns < 1 || turns > 10000 || tokens < 1 || duration <= 0 || duration > 10*time.Minute {
		return nil, errWebRuntimeConfig
	}
	serviceCtx, cancel := context.WithCancel(ctx)
	r := &webRuntime{ctx: serviceCtx, cancel: cancel}
	c := cfg.Runtime
	businessRoot := filepath.Join(cfg.Roots.State, "business-mock")
	permit, err := scheduler.Acquire(cfg.Roots.State, c.DeploymentID, c.MachineID)
	if err != nil {
		return r, err
	}
	r.permit = permit
	pool, err := storage.OpenPool(serviceCtx, c.DSNFile, []string{cfg.Roots.Corpora, cfg.Roots.Workspaces, c.TraceRoot})
	if err != nil {
		return r, err
	}
	r.pool = pool
	db, err := storage.New(pool, c.Schema, 5*time.Second)
	if err != nil {
		return r, err
	}
	r.db = db
	if err := webStartupOperation(serviceCtx, db.CheckVersion); err != nil {
		return r, err
	}
	if err := webStartupOperation(serviceCtx, func(op context.Context) error { return db.StartInstance(op, permit) }); err != nil {
		return r, err
	}
	catalog, err := workspace.NewCatalog(cfg.Corpora)
	if err != nil {
		return r, err
	}
	r.catalog = catalog
	manager, err := workspace.NewManager(cfg.Roots, catalog, workspace.DefaultLimits())
	if err != nil {
		return r, err
	}
	r.manager, r.workspaces = manager, manager
	if err := webStartupOperation(serviceCtx, func(op context.Context) error {
		pending, err := db.PendingSessionDeletions(op)
		if err != nil {
			return err
		}
		for _, deletion := range pending {
			if err := manager.RemoveCommitted(op, deletion); err != nil {
				return err
			}
			if err := db.FinalizeSessionDeletion(op, deletion.Owner, deletion.ID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return r, err
	}
	sources, err := db.StartupWorkspaces(serviceCtx, permit, workspace.DefaultLimits().MaxWorkspaces)
	if err != nil {
		return r, err
	}
	var expected []workspace.Workspace
	for _, s := range sources {
		if s.Model != c.Model.Name {
			return r, workspace.ErrReconcile
		}
		expected = append(expected, workspace.Workspace{Journal: s.Journal, WorkDir: s.WorkDir})
	}
	if err := webStartupOperation(serviceCtx, func(op context.Context) error { return manager.VerifyStartup(op, expected) }); err != nil {
		return r, err
	}
	allocator, err := workspace.NewTraceAllocator(manager, c.TraceRoot, workspace.DefaultTraceLimits())
	if err != nil {
		return r, err
	}
	r.trace = allocator
	// No current executor can exist here: StartInstance recovered the previous
	// holder and this process has not constructed a Worker or admitted requests.
	if err := allocator.PruneExpiredAtStartup(serviceCtx, func(op context.Context, a workspace.TraceAllocation) (bool, error) {
		return db.ConfirmPriorTrace(op, permit, a)
	}); err != nil {
		return r, err
	}
	cursor, err := openCursorKey(cfg.Roots.State)
	if err != nil {
		return r, err
	}
	key, err := readWebAPIKey(c.Model.APIKeyFile, cfg.Roots, c.TraceRoot)
	if err != nil {
		return r, err
	}
	backend, err := modelcall.NewOpenAIBackend(c.Model.backendConfig(key))
	if err != nil {
		return r, err
	}
	slots, err := scheduler.NewCallSlots(scheduler.CallSlotLimits{Global: c.GlobalCalls, PerTenant: c.PerTenantCalls,
		MaxWaiters: c.MaxCallWaiters, PerTenantWaiters: c.PerTenantWaiters, WaitTimeout: time.Duration(c.CallWaitSeconds) * time.Second})
	if err != nil {
		return r, err
	}
	r.slots = slots
	repo, err := executor.NewPostgresRepository(db, permit)
	if err != nil {
		return r, err
	}
	authorize, err := executor.NewWorkspaceAuthorizerWithArtifacts(db, manager, c.Model.Name, allocator)
	if err != nil {
		return r, err
	}
	execConfig := c.executorConfig(backend, turns, tokens, duration)
	execConfig.Preview = r.previews.publish
	if err := db.BusinessStartup(serviceCtx, permit, businessRoot, c.businessModelID(), c.BusinessMock); err != nil {
		return r, err
	}
	if c.BusinessMock {
		// Do not repair, chmod or clean a previous allocation on startup.
		if err := os.Mkdir(businessRoot, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return r, err
		}
		execConfig.Business, err = c.travelBusiness(time.Now, db)
		if err != nil {
			return r, err
		}
		execConfig.Business.Root = businessRoot
	}
	e, err := executor.New(repo, authorize, slots, execConfig)
	if err != nil {
		return r, err
	}
	r.execution = e
	var queue executor.Queue = repo
	if c.BusinessMock {
		queue = executor.BusinessQueue{PostgresRepository: repo}
	}
	worker, err := executor.NewWorker(serviceCtx, e, queue, executor.WorkerConfig{Concurrency: c.Concurrency,
		Limits:       storage.ExecutionLimits{Global: c.Concurrency, PerTenant: c.PerTenantExecutors},
		PollInterval: 200 * time.Millisecond, OperationTimeout: 5 * time.Second})
	if err != nil {
		return r, err
	}
	r.worker = worker
	r.history = &historyReader{db: db, catalog: catalog, cursor: cursor, slots: make(chan struct{}, 2)}
	r.replay = eventstream.NewWithState(r.history.streamPage, r.history.streamState)
	r.replayListenerDone = make(chan struct{})
	go func() {
		defer close(r.replayListenerDone)
		db.ListenReplay(serviceCtx, r.replay.Wake, r.replay.WakeAll)
	}()
	if c.BusinessArchive {
		r.archiveDone = make(chan struct{})
		go func() {
			defer close(r.archiveDone)
			ticker := time.NewTicker(5 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-serviceCtx.Done():
					return
				case <-ticker.C:
					sid, err := db.ArchiveBusiness(serviceCtx, permit)
					if err != nil {
						if serviceCtx.Err() == nil {
							log.Print("[Web] 业务归档已暂停，需核对持久状态")
						}
						return
					}
					if sid != "" {
						r.replay.Wake(sid)
					}
				}
			}
		}()
	}
	r.runs = &durableRuns{db: db, permit: permit, catalog: catalog, limits: c.QueueLimits.storage(),
		notify: worker.Notify, lost: r.Stop}
	r.business = &webBusinessService{db: db, permit: permit, root: businessRoot, model: c.businessModelID(), enabled: c.BusinessMock, limits: c.QueueLimits.storage(), notify: worker.Notify, lost: r.Stop}
	if c.HotelBooking {
		r.business.booking = db
	}
	if c.ExpenseSubmission {
		r.business.submission = db
	}
	r.outputs = &runOutputs{db: db, files: allocator, catalog: catalog, fault: r.Stop}
	r.sessions = &durableSessions{db: db, workspaces: manager, catalog: catalog, model: c.Model.Name,
		checkPermit: permitCheck(permit), fault: r.Stop}
	r.gate.Lock()
	r.accepting = true
	r.gate.Unlock()
	r.watchWorker()
	if err := serviceCtx.Err(); err != nil {
		return r, err
	}
	return r, nil
}

// Set a finite deadline and reject late nil ACKs, but always join the actual
// operation. A blocked filesystem/driver cannot be abandoned in a goroutine.
func webStartupOperation(ctx context.Context, fn func(context.Context) error) error {
	op, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := fn(op)
	if err == nil {
		err = op.Err()
	}
	return err
}

func (r *webRuntime) watchWorker() {
	r.watchDone = make(chan struct{})
	go func() {
		defer close(r.watchDone)
		select {
		case <-r.ctx.Done():
		case <-r.worker.Done():
		}
		r.Stop()
	}()
}
