package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/executor"
	"github.com/caogenwang/go-tiny-claw/internal/platform/modelcall"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
)

var errWebRuntimeConfig = errors.New("invalid trusted Web runtime configuration")

// These are administrator fields, not API DTOs. Credentials are private file
// references only; no DSN/key value is accepted via JSON, flags or environment.
type webRuntimeConfig struct {
	DeploymentID        string          `json:"deployment_id"`
	MachineID           string          `json:"machine_id"`
	DSNFile             string          `json:"dsn_file"`
	Schema              string          `json:"schema"`
	TraceRoot           string          `json:"trace_root"`
	Concurrency         int             `json:"concurrency"`
	PerTenantExecutors  int             `json:"per_tenant_executors"`
	GlobalCalls         int             `json:"global_calls"`
	PerTenantCalls      int             `json:"per_tenant_calls"`
	MaxCallWaiters      int             `json:"max_call_waiters"`
	PerTenantWaiters    int             `json:"per_tenant_waiters"`
	CallWaitSeconds     int             `json:"call_wait_seconds"`
	MaxCalls            int             `json:"max_calls"`
	SessionTokenCeiling int             `json:"session_token_ceiling"`
	Thinking            bool            `json:"thinking"`
	BusinessMock        bool            `json:"business_mock,omitempty"`
	BusinessArchive     bool            `json:"business_archive,omitempty"`
	HotelBooking        bool            `json:"hotel_booking,omitempty"`
	ExpenseSubmission   bool            `json:"expense_submission,omitempty"`
	BusinessLocalModel  *webModelConfig `json:"business_local_model,omitempty"`
	Model               webModelConfig  `json:"model"`
	// Acceptance quotas over ALL nonterminal runs (queued/running/cancel_requested).
	QueueLimits webQueueLimits `json:"queue_limits"`
}

type webQueueLimits struct {
	Global     int `json:"global"`
	PerTenant  int `json:"per_tenant"`
	PerUser    int `json:"per_user"`
	PerSession int `json:"per_session"`
}

func (l webQueueLimits) storage() storage.QueueLimits {
	return storage.QueueLimits{Global: l.Global, PerTenant: l.PerTenant, PerUser: l.PerUser, PerSession: l.PerSession}
}

type webModelConfig struct {
	BaseURL           string `json:"base_url"`
	Name              string `json:"name"`
	APIKeyFile        string `json:"api_key_file,omitempty"`
	BoundsVerified    bool   `json:"bounds_verified"`
	QwenRawVerified   bool   `json:"qwen_raw_verified,omitempty"`
	InputTokenCeiling int    `json:"input_token_ceiling"`
	OutputLimit       int    `json:"output_limit"`
	TimeoutSeconds    int    `json:"timeout_seconds"`
	MaxRequestBytes   int    `json:"max_request_bytes"`
	MaxResponseBytes  int    `json:"max_response_bytes"`
}

func (c webModelConfig) backendConfig(key string) modelcall.OpenAIConfig {
	return modelcall.OpenAIConfig{BaseURL: c.BaseURL, Model: c.Name, APIKey: key,
		BoundsVerified: c.BoundsVerified, QwenRawVerified: c.QwenRawVerified, InputTokenCeiling: c.InputTokenCeiling,
		MaxOutputTokens: c.OutputLimit, Timeout: time.Duration(c.TimeoutSeconds) * time.Second,
		MaxRequestBytes: c.MaxRequestBytes, MaxResponseBytes: c.MaxResponseBytes}
}

// Both providers use the same verified deployment backend. Executor creates a
// per-run Group with one shared budget, slots and cancellation context. Supplying
// a summary spec does not enable compaction: Compact deliberately stays zero.
func (c *webRuntimeConfig) executorConfig(backend modelcall.Backend, turns, tokens int, duration time.Duration) executor.Config {
	spec := modelcall.Spec{Backend: backend, OutputLimit: c.Model.OutputLimit, Timeout: time.Duration(c.Model.TimeoutSeconds) * time.Second}
	return executor.Config{
		MaxExecutors: c.Concurrency, TokenAllowance: tokens, SessionTokenCeiling: c.SessionTokenCeiling,
		MaxCalls: c.MaxCalls, MaxTurns: turns, MaxDuration: duration,
		PollInterval: 200 * time.Millisecond, OperationTimeout: 5 * time.Second,
		Main: spec, Summary: &spec, Thinking: c.Thinking,
	}
}

func (c *webRuntimeConfig) validate() error {
	if c == nil || !scheduler.ValidIdentifier(c.DeploymentID) || !scheduler.ValidIdentifier(c.MachineID) || !filepath.IsAbs(c.DSNFile) || !filepath.IsAbs(c.TraceRoot) || c.Schema == "" || c.Concurrency < 1 || c.Concurrency > 10000 || c.PerTenantExecutors < 1 || c.PerTenantExecutors > c.Concurrency || c.GlobalCalls < 1 || c.GlobalCalls > 10000 || c.PerTenantCalls < 1 || c.PerTenantCalls > c.GlobalCalls || c.MaxCallWaiters < 0 || c.MaxCallWaiters > 100000 || c.PerTenantWaiters < 0 || c.PerTenantWaiters > c.MaxCallWaiters || c.CallWaitSeconds < 1 || c.CallWaitSeconds > 60 || c.MaxCalls < 1 || c.MaxCalls > 10000 || c.SessionTokenCeiling < 0 || c.Model.TimeoutSeconds < 1 || c.Model.TimeoutSeconds > 60 || (c.Model.APIKeyFile != "" && !filepath.IsAbs(c.Model.APIKeyFile)) {
		return errWebRuntimeConfig
	}
	if (c.BusinessArchive || c.HotelBooking || c.ExpenseSubmission) && !c.BusinessMock || c.Model.QwenRawVerified || !c.QueueLimits.storage().Valid() {
		return errWebRuntimeConfig
	}
	if !regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`).MatchString(c.Schema) || c.Schema == "public" || strings.HasPrefix(c.Schema, "pg_") {
		return errWebRuntimeConfig
	}
	// Constructor validation is local, makes no HTTP request, and retains no
	// connections. A placeholder verifies that a private key file is REQUIRED
	// for a non-loopback endpoint; it is never sent or used by the real backend.
	key := ""
	if c.Model.APIKeyFile != "" {
		key = "configuration-validation-only"
	}
	if _, err := c.businessModelSpec(); err != nil {
		return errWebRuntimeConfig
	}
	if _, err := modelcall.NewOpenAIBackend(c.Model.backendConfig(key)); err != nil {
		return errWebRuntimeConfig
	}
	return nil
}

// The application, not the assistant, loads credentials at runtime. Reject
// readable-root aliases, links, multiple hard links, replacement and uncertain
// Close. Never propagate raw contents/path/OS errors to logs or public DTOs.
func readWebAPIKey(name string, roots workspace.Roots, traceRoot string) (key string, err error) {
	if name == "" {
		return "", nil // Backend constructor permits this only for local mocks.
	}
	if !filepath.IsAbs(name) {
		return "", errWebRuntimeConfig
	}
	parent, e := filepath.EvalSymlinks(filepath.Dir(name))
	if e != nil {
		return "", errWebRuntimeConfig
	}
	name = filepath.Join(parent, filepath.Base(name))
	for _, dir := range []string{roots.Corpora, roots.Workspaces, traceRoot} {
		rootInfo, e := os.Stat(dir)
		if e != nil {
			return "", errWebRuntimeConfig
		}
		for parent := filepath.Dir(name); ; parent = filepath.Dir(parent) {
			info, e := os.Stat(parent)
			if e != nil || os.SameFile(rootInfo, info) {
				return "", errWebRuntimeConfig
			}
			if filepath.Dir(parent) == parent {
				break
			}
		}
	}
	root, e := os.OpenRoot(filepath.Dir(name))
	if e != nil {
		return "", errWebRuntimeConfig
	}
	defer func() {
		if root.Close() != nil {
			key, err = "", errWebRuntimeConfig
		}
	}()
	info, e := root.Lstat(filepath.Base(name))
	if e != nil || info.Mode().Perm()&0077 != 0 || info.Size() < 1 || info.Size() > 4096 {
		return "", errWebRuntimeConfig
	}
	file, e := workspace.OpenRegularRead(root, filepath.Base(name))
	if e != nil {
		return "", errWebRuntimeConfig
	}
	after, statErr := file.Stat()
	raw, readErr := io.ReadAll(io.LimitReader(file, 4097))
	closeErr := file.Close()
	if statErr != nil || !os.SameFile(info, after) || readErr != nil || closeErr != nil || len(raw) > 4096 {
		return "", errWebRuntimeConfig
	}
	key = strings.TrimSpace(string(raw))
	if key == "" || strings.ContainsAny(key, "\r\n\x00") {
		return "", errWebRuntimeConfig
	}
	return key, nil
}
