//go:build linux || darwin

package scheduler

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
)

type permitRecord struct {
	DeploymentID string `json:"deployment_id"`
	MachineID    string `json:"machine_id"`
	LockID       string `json:"lock_id"`
}

// Acquire requires an existing, private LOCAL state directory. The fixed file
// is never truncated/deleted or stolen by timeout/PID. Kernel flock release is
// proof that its former local holder no longer holds the execution permit;
// storage additionally checks the persistent machine/lock identity before it
// treats the registered older generation as stopped.
func Acquire(stateRoot, deploymentID, machineID string) (*Permit, error) {
	if !filepath.IsAbs(stateRoot) || !ValidIdentifier(deploymentID) || !ValidIdentifier(machineID) {
		return nil, ErrPermitLost
	}
	root, err := os.Lstat(stateRoot)
	if err != nil || !root.IsDir() || root.Mode().Perm()&0077 != 0 {
		return nil, ErrPermitLost
	}
	real, err := filepath.EvalSymlinks(stateRoot)
	if err != nil {
		return nil, ErrPermitLost
	}
	stateRoot = real // Canonicalize ancestor aliases, e.g. macOS /var -> /private/var.
	sum := sha256.Sum256([]byte(deploymentID))
	name := filepath.Join(stateRoot, "deployment-"+hex.EncodeToString(sum[:])+".lock")
	old, err := os.Lstat(name)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, ErrPermitLost
	}
	if err == nil && (!old.Mode().IsRegular() || old.Mode().Perm()&0077 != 0) {
		return nil, ErrPermitLost
	}
	f, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, ErrPermitLost
	}
	keep := false
	defer func() {
		if !keep {
			f.Close()
		}
	}()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || (old != nil && !os.SameFile(old, info)) {
		return nil, ErrPermitLost
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrAlreadyRunning
		}
		return nil, ErrPermitLost
	}
	current, err := os.Lstat(name)
	if err != nil || !os.SameFile(current, info) {
		return nil, ErrPermitLost
	}
	if info.Size() > 4096 {
		return nil, ErrUnknownExecutor
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, ErrPermitLost
	}
	raw, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(raw) > 4096 {
		return nil, ErrUnknownExecutor
	}
	record := permitRecord{DeploymentID: deploymentID, MachineID: machineID}
	if len(raw) == 0 {
		record.LockID, err = auth.RandomToken()
		if err != nil {
			return nil, err
		}
		raw, err = json.Marshal(record)
		if err != nil {
			return nil, err
		}
		if n, err := f.Write(raw); err != nil || n != len(raw) {
			return nil, ErrPermitLost
		}
		if err := f.Sync(); err != nil {
			return nil, ErrPermitLost
		}
		// Persist a newly created directory entry before registering its identity.
		dir, err := os.Open(stateRoot)
		if err != nil {
			return nil, ErrPermitLost
		}
		syncErr := dir.Sync()
		closeErr := dir.Close()
		if errors.Join(syncErr, closeErr) != nil {
			return nil, ErrPermitLost
		}
	} else {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if dec.Decode(&record) != nil || record.DeploymentID != deploymentID || record.MachineID != machineID || len(record.LockID) != 43 {
			return nil, ErrUnknownExecutor
		}
		var extra any
		if dec.Decode(&extra) != io.EOF {
			return nil, ErrUnknownExecutor
		}
	}
	instance, err := auth.RandomToken()
	if err != nil {
		return nil, err
	}
	generation, err := auth.RandomToken()
	if err != nil {
		return nil, err
	}
	p := &Permit{gate: make(chan struct{}, 1), file: f, identity: Identity{deploymentID, machineID, record.LockID, instance, generation}}
	p.check = func() error {
		rootNow, err := os.Lstat(stateRoot)
		if err != nil || !rootNow.IsDir() || rootNow.Mode().Perm()&0077 != 0 || !os.SameFile(root, rootNow) {
			return ErrPermitLost
		}
		now, err := os.Lstat(name)
		if err != nil || !now.Mode().IsRegular() || now.Mode().Perm()&0077 != 0 || !os.SameFile(info, now) || now.Size() != int64(len(raw)) {
			return ErrPermitLost
		}
		current := make([]byte, len(raw))
		if n, err := f.ReadAt(current, 0); err != nil || n != len(raw) || !bytes.Equal(current, raw) {
			return ErrPermitLost
		}
		return nil
	}
	p.gate <- struct{}{}
	keep = true
	return p, nil
}
