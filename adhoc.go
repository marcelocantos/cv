// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// Ad-hoc commands: run an arbitrary command (`cv [--pool name] [--priority N] -- <cmd>...`)
// without needing a cvfile, while still sharing machine-wide pool leases,
// priorities, detached jobs, and webhooks.

package cv

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// ValidatePoolName checks that name is a legal pool identifier.
func ValidatePoolName(name string) error {
	if !validPoolName(name) {
		return fmt.Errorf("invalid pool name %q: must start with a letter or digit and contain only letters, digits, '.', '_' or '-'", name)
	}
	return nil
}

// AdhocCommandArgs configures a plain command run (after `--`).
type AdhocCommandArgs struct {
	Pool     string
	Needs    CapacityNeeds
	Priority int
	Argv     []string
	// Implicit is set when the pool was not asked for but taken from the
	// implicit-pool setting (admission.go).
	Implicit bool
}

// RunAdhocCommand runs argv directly, optionally gating on Needs and
// holding a slot in Pool at Priority. It returns the command's exit status.
func RunAdhocCommand(args *AdhocCommandArgs) (int, error) {
	if len(args.Argv) == 0 {
		return 1, fmt.Errorf("missing command after --")
	}
	if args.Pool == "" && args.Needs.Empty() {
		cmd := exec.Command(args.Argv[0], args.Argv[1:]...)
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		err := cmd.Run()
		return exitCodeOf(err), err
	}

	if args.Pool != "" {
		if err := ValidatePoolName(args.Pool); err != nil {
			return 1, err
		}
	}
	ledger, err := OpenLedger("")
	if err != nil {
		return 1, err
	}
	defer ledger.Close()

	dir, err := os.Getwd()
	if err != nil {
		return 1, err
	}

	// A command that runs inside a slot of this pool uses that slot.
	pool := args.Pool
	if pool != "" && ledger.HoldsOwnSlot(pool) {
		pool = ""
	}

	sizes, err := LoadPoolSizes()
	if err != nil {
		return 1, err
	}
	size := defaultPoolSize
	if pool != "" {
		if s, ok := sizes[args.Pool]; ok {
			size = s
		}
	}

	var capLease *Lease
	var lease *Lease
	token := newToken()
	poolReq := LeaseRequest{
		Pool:     args.Pool,
		Priority: args.Priority,
		Owner:    fmt.Sprintf("%s in %s", strings.Join(args.Argv, " "), dir),
		Token:    token,
		JobID:    CurrentJobID(),
	}
	if args.Needs.Empty() {
		if pool != "" {
			lease, err = ledger.Acquire(&AcquireArgs{
				LeaseRequest: poolReq,
				Size:         size,
				Waiting: func() {
					fmt.Fprintf(os.Stderr, "cv: %q is waiting for pool %q\n", args.Argv[0], args.Pool)
				},
			})
			if err != nil {
				return 1, err
			}
		}
	} else {
		src := NewMachineCapacity()
		warned := false
		announcedPool := false
		var capQueued int64
		poolBackoff := poolPollInterval
		for {
			if pool != "" {
				room, err := ledger.poolHasRoom(pool, size)
				if err != nil {
					return 1, err
				}
				if !room {
					if !announcedPool {
						announcedPool = true
						fmt.Fprintf(os.Stderr, "cv: %q is waiting for pool %q\n", args.Argv[0], args.Pool)
					}
					time.Sleep(poolPollInterval)
					continue
				}
			}
			capLease, err = ledger.AcquireCapacity(&AcquireCapacityArgs{
				LeaseRequest: LeaseRequest{
					Priority:   args.Priority,
					Owner:      fmt.Sprintf("%s (%s) in %s", strings.Join(args.Argv, " "), args.Needs.String(), dir),
					JobID:      CurrentJobID(),
					QueuedUpMS: capQueued,
				},
				Needs:  args.Needs,
				Source: src,
				Waiting: func(reason string) {
					fmt.Fprintf(os.Stderr, "cv: %q is waiting for capacity (%s)\n", args.Argv[0], reason)
				},
				Unavailable: func(endpoint string) {
					if !warned {
						warned = true
						fmt.Fprintf(os.Stderr, "cv: loadmon unavailable at %s; %s\n", endpoint, waitingForCapacityReading)
					}
				},
			})
			if err != nil {
				return 1, err
			}
			if pool == "" {
				break
			}
			lease, err = ledger.TryAcquire(&AcquireArgs{LeaseRequest: poolReq, Size: size})
			if errors.Is(err, errPoolBusy) {
				if capQueued == 0 && capLease != nil {
					capQueued = capLease.QueuedUpMS()
				}
				_ = capLease.Release()
				capLease = nil
				time.Sleep(poolBackoff)
				if poolBackoff < 2*time.Second {
					poolBackoff *= 2
				}
				continue
			}
			if err != nil {
				_ = capLease.Release()
				return 1, err
			}
			break
		}
	}
	defer func() {
		if capLease != nil {
			_ = capLease.Release()
		}
	}()

	if pool == "" {
		cmd := exec.Command(args.Argv[0], args.Argv[1:]...)
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		err = cmd.Run()
		var relErr error
		if capLease != nil {
			relErr = capLease.Release()
		}
		capLease = nil
		if err != nil {
			return exitCodeOf(err), errors.Join(err, relErr)
		}
		if relErr != nil {
			return 1, relErr
		}
		return 0, nil
	}

	err = runLeasedCommand(args.Argv, lease, token, args.Implicit)
	select {
	case <-lease.Lost():
		err = errors.Join(fmt.Errorf("%q lost its lease on pool %q while running", args.Argv[0], args.Pool), err)
	default:
	}
	relErr := lease.Release()
	if capLease != nil {
		relErr = errors.Join(relErr, capLease.Release())
		capLease = nil
	}
	if err != nil {
		return exitCodeOf(err), errors.Join(err, relErr)
	}
	if relErr != nil {
		return 1, relErr
	}
	return 0, nil
}

// runLeasedCommand executes argv inside a UUID-tagged shell process group
// using `"$@"` so argument boundaries are preserved verbatim, the UUID
// stays visible in the shell's cmdline and env, and losing the lease stops
// the process group immediately.
func runLeasedCommand(argv []string, lease *Lease, token string, implicit bool) error {
	select {
	case <-lease.Lost():
		return fmt.Errorf("lease lost before command started")
	default:
	}
	script := "# cv-lease=" + token + "\n\"$@\"\nexit $?"
	shArgs := make([]string, 0, len(argv)+3)
	shArgs = append(shArgs, "-c", script, "sh")
	shArgs = append(shArgs, argv...)

	cmd := exec.Command("sh", shArgs...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	env := os.Environ()
	if implicit {
		env = withHeldLease(env, token) // the command's own cv work in default reuses this slot
	}
	cmd.Env = append(env, "CV_LEASE_TOKEN="+token)
	cmd.SysProcAttr = recipeProcAttr()
	if err := cmd.Start(); err != nil {
		return err
	}
	pgid := cmd.Process.Pid
	_ = lease.SetProcess(pgid, pgid)
	untrack := trackRecipe(pgid, token)
	defer untrack()

	done := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-done:
		case <-lease.Lost():
			_ = killVerifiedProcessGroup(pgid, token, stalledKillGrace)
		}
	}()
	err := cmd.Wait()
	close(done)
	<-watcherDone
	return err
}

func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if code := ee.ExitCode(); code > 0 {
			return code
		}
	}
	return 1
}
