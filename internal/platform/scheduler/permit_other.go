//go:build !linux && !darwin

package scheduler

// Unsupported platforms fail closed rather than pretending to provide the local
// process-lifetime lock required by Web single-instance recovery. CLI is unchanged.
func Acquire(stateRoot, deploymentID, machineID string) (*Permit, error) {
	return nil, ErrPermitLost
}
