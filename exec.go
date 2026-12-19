// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// Executor runs build recipes.
type Executor struct {
	*execution
	cache             *HashCache
	graph             *Graph
	state             *BuildState
	vars              *Vars
	configSuffix      string // "" or e.g. "debug-asan"; partitions depfile and state paths
	checkpointMu      sync.Mutex
	lastCheckpoint    time.Time // when the build database was last saved mid-run
	checkpointPending bool      // a deferred save is already scheduled
}

// execution owns the invocation-wide scheduler. A configuration changes
// the graph and checkpoint destination, never the job limit or job table.
type execution struct {
	views   map[*Graph]*Executor
	verbose bool
	force   bool // -B: unconditional rebuild
	dryRun  bool // -n: print commands without executing
	verify  bool // --verify: error on undeclared reads of in-graph targets

	mu       sync.Mutex
	building map[string]*buildResult // singleflight dedup
	sem      chan struct{}           // recipe concurrency limiter; nil = unlimited
	outputMu sync.Mutex              // serializes buffered output flushes

	priority    int // standing of this run's pool requests; higher goes first
	poolOnce    sync.Once
	poolSizes   map[string]int // machine-wide pool sizes, read on first use
	ledger      *Ledger        // the machine's ledger, opened on first use
	poolErr     error
	capSource   CapacitySource  // live capacity signal (default loadmon)
	capWarnOnce sync.Once       // warns at most once if loadmon is unavailable
	warned      map[string]bool // undefined recipe variables already reported this run
}

// checkpointInterval bounds how much completed work a killed cv process can
// lose: file rules finished within this window are rebuilt on the next run.
// Saving after every rule would rewrite the whole database once per target.
const checkpointInterval = time.Second

// buildResult tracks the in-progress or completed build of a target.
// Multiple targets from the same multi-output rule share one buildResult.
type buildResult struct {
	done chan struct{}
	err  error
}

// ExecutorArgs configures a new Executor. All fields are optional; the
// zero value is a reasonable serial-debug mode (one job at a time, no
// extras). `Jobs == -1` (the conventional "auto") is mapped to NumCPU.
type ExecutorArgs struct {
	Verbose        bool
	Force          bool           // -B: unconditional rebuild
	DryRun         bool           // -n: print commands without executing
	Verify         bool           // --verify: error on undeclared in-graph reads
	Jobs           int            // 0 = unlimited, -1 = NumCPU
	ConfigSuffix   string         // partitions depfile/state paths
	Priority       int            // standing in pool queues; higher is admitted first
	CapacitySource CapacitySource // optional override for live machine capacity (default loadmon)
}

// NewExecutor constructs an Executor. Pass nil for args to take all
// zero-value defaults.
func NewExecutor(graph *Graph, state *BuildState, vars *Vars, args *ExecutorArgs) *Executor {
	if args == nil {
		args = &ExecutorArgs{}
	}
	jobs := args.Jobs
	if jobs < 0 {
		jobs = runtime.NumCPU()
	}

	var sem chan struct{}
	if jobs > 0 {
		sem = make(chan struct{}, jobs)
	}
	// jobs == 0: sem stays nil → unlimited concurrency

	e := &Executor{
		graph: graph, state: state, vars: vars, configSuffix: args.ConfigSuffix,
		execution: &execution{
			verbose: args.Verbose, force: args.Force, dryRun: args.DryRun, verify: args.Verify,
			priority: args.Priority, capSource: args.CapacitySource,
			building: make(map[string]*buildResult), sem: sem, warned: make(map[string]bool),
		},
	}
	e.cache = NewHashCache()
	e.cache.graph = graph
	e.views = map[*Graph]*Executor{graph: e}
	return e
}

// Build builds the given target and all its dependencies.
// Safe to call concurrently from multiple goroutines.
func (e *Executor) Build(target string) error {
	return e.build(target, nil)
}

// Save writes each configuration once after all builds have settled.
func (e *Executor) Save() error {
	if e.dryRun {
		return nil
	}
	var err error
	for _, view := range e.views {
		err = errors.Join(err, view.state.Save(view.configSuffix))
	}
	return err
}

func (e *Executor) configured(configs []string) (*Executor, error) {
	g, err := e.graph.configured(configs)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if view := e.views[g]; view != nil {
		return view, nil
	}
	view := &Executor{execution: e.execution, graph: g, vars: g.vars, state: g.state, configSuffix: strings.Join(configs, "-")}
	view.cache = NewHashCache()
	view.cache.graph = g
	e.views[g] = view
	return view, nil
}

// Include the configuration in both cycle checks and the shared result key.
func (e *Executor) build(target string, path []string) error {
	var requires []string
	if name, configs, ok := e.graph.configuredRequest(target); ok {
		view, err := e.configured(configs)
		if err != nil {
			return err
		}
		if view != e {
			requires = view.graph.requirementsBefore(name)
		}
		e, target = view, name
	}
	id := e.graph.qualified(target)
	if slices.Contains(path, id) {
		return fmt.Errorf("dependency cycle: %s -> %s", strings.Join(path, " -> "), id)
	}
	chain := append(slices.Clip(path), id)
	for _, req := range requires {
		if err := e.build(req, chain); err != nil {
			return err
		}
	}
	e.mu.Lock()
	if res, ok := e.building[id]; ok {
		e.mu.Unlock()
		<-res.done
		return res.err
	}

	// Resolve rule under lock to discover co-targets for multi-output dedup.
	// Graph.Resolve is read-only and safe to call here.
	rule, err := e.graph.Resolve(target)
	if err != nil {
		e.mu.Unlock()
		return err
	}

	res := &buildResult{done: make(chan struct{})}
	for _, t := range rule.targets {
		e.building[e.graph.qualified(t)] = res
	}
	e.mu.Unlock()

	for _, t := range rule.targets {
		if t != target {
			chain = append(chain, e.graph.qualified(t))
		}
	}
	err = e.doBuild(target, rule, chain)
	res.err = err
	close(res.done)
	return err
}

func (e *Executor) doBuild(target string, rule *resolvedRule, path []string) error {
	// Build all prerequisites concurrently
	allPrereqs := make([]string, 0, len(rule.prereqs)+len(rule.orderOnlyPrereqs))
	allPrereqs = append(allPrereqs, rule.prereqs...)
	allPrereqs = append(allPrereqs, rule.orderOnlyPrereqs...)

	errs := make([]error, len(allPrereqs))
	var wg sync.WaitGroup
	for i, p := range allPrereqs {
		wg.Add(1)
		go func(idx int, prereq string) {
			defer wg.Done()
			errs[idx] = e.build(prereq, path)
		}(i, p)
	}
	wg.Wait()

	// Check for prereq errors
	for i, err := range errs {
		if err != nil {
			return fmt.Errorf("building %q for %q: %w", allPrereqs[i], target, err)
		}
	}

	// No recipe = leaf node or prerequisite-only rule. Two kinds still go
	// on: a gated rule with no recipe is a checkpoint that waits at its
	// gate, and a [once] task with no recipe (an alias) is recorded, so
	// that its dependents see the same run stamp until its inputs change.
	if len(rule.recipe) == 0 && rule.gate == "" && !rule.once {
		return nil
	}

	// A scanned rule's discovered prerequisites from its last run are
	// built first, so a generated header it read is current before the
	// staleness check hashes it. The scan itself runs only once the rule
	// is known to be stale (🎯T2.2).
	if !rule.isTask && rule.scan != "" && e.graph != nil {
		if ts := e.state.GetTarget(rule.target); ts != nil {
			for _, p := range ts.DiscoveredPrereqs {
				if e.graph.HasRuleFor(p) {
					if berr := e.build(p, path); berr != nil {
						return fmt.Errorf("discovered %q for %q: %w", p, rule.target, berr)
					}
				}
			}
		}
	}

	// Check staleness (only normal prereqs affect staleness)
	recipeText := e.expandRecipe(rule)
	fingerprint := e.expandFingerprint(rule)
	if rule.tracksState() && !e.force && !e.state.IsStale(rule.targets, rule.prereqs, recipeText, fingerprint, rule.once, e.cache) {
		if e.verbose {
			e.outputMu.Lock()
			fmt.Fprintf(os.Stderr, "cv: %q is up to date\n", rule.target)
			e.outputMu.Unlock()
		}
		if rule.gate != "" && currentJobID != "" && !e.dryRun {
			// Already passed in an earlier run: tick it off the job's plan.
			e.logf("%s%s\n", stepPrefix, gateStepText(rule.target, e.expandRuleText(rule, rule.gate)))
		}
		return nil
	}

	// Scan pre-pass (DESIGN.md §11.4): a stale rule that declares a
	// [scan: …] cheap analysis command runs it and builds any in-graph
	// paths it discovers before the heavy recipe. Discovered paths are
	// folded into the soft-edge set so they also invalidate on the next
	// run. A dry run prints the recipe without scanning.
	// The last scan is reused when its command and everything it read
	// are unchanged (🎯T1.4).
	var scanDiscovered []string
	var scan *scanRecord
	if !rule.isTask && rule.scan != "" && !e.dryRun {
		cmdText, hash := e.scanCommand(rule)
		if result, ok := e.recordedScan(rule, hash); ok {
			scanDiscovered = result
		} else {
			var serr error
			scanDiscovered, serr = e.runScan(rule, cmdText)
			if serr != nil {
				return fmt.Errorf("scan for %q: %w", rule.target, serr)
			}
		}
		// Build any in-graph paths the scan discovered, before the heavy
		// recipe runs. Leaf paths need no build.
		for _, p := range scanDiscovered {
			if e.graph != nil && e.graph.HasRuleFor(p) {
				if berr := e.build(p, path); berr != nil {
					return fmt.Errorf("scan-discovered %q for %q: %w", p, rule.target, berr)
				}
			}
		}
		scan = &scanRecord{hash: hash, inputs: map[string]string{}, result: scanDiscovered}
		for _, p := range append(slices.Clone(rule.prereqs), scanDiscovered...) {
			if h, err := e.cache.Hash(p); err == nil {
				scan.inputs[p] = h
			}
		}
	}

	// A gated rule waits here, before it asks for any pool or capacity,
	// so a gate held open for hours holds nothing else up.
	if rule.gate != "" {
		if err := e.passGate(rule); err != nil {
			return err
		}
	}
	if len(rule.recipe) == 0 {
		// Nothing to run. A [once] alias or checkpoint is recorded: its
		// fresh run stamp is what tells its dependents its inputs changed,
		// and a passed checkpoint is not asked again.
		if rule.once && !e.dryRun {
			e.state.Record(rule.targets, rule.prereqs, recipeText, fingerprint, rule.once, nil, nil, e.cache)
			e.checkpoint(rule.once)
		}
		return nil
	}
	if rule.gate != "" && currentJobID != "" && !e.dryRun {
		e.logf("%sRun %s\n", stepPrefix, rule.target)
	}

	// Acquire machine capacity and pool slots before a -j slot: a recipe
	// waiting for a shared resource must not also hold up unrelated recipes.
	// If a [preempt: kill] recipe is revoked by higher-priority work, its
	// outputs are not recorded and this loop re-queues only this node.
	var capQueued int64
	poolBackoff := poolPollInterval
	for {
		var leaseToken string
		if (!rule.needs.Empty() || rule.pool != "") && !e.dryRun {
			leaseToken = newToken()
		}

		needPool := rule.pool != "" && !e.dryRun && !e.holdsOwnSlot(rule.pool)
		if needPool && !rule.needs.Empty() {
			if err := e.ensureLedger(); err != nil {
				return err
			}
			size, ok := e.poolSizes[rule.pool]
			if !ok {
				size = defaultPoolSize
			}
			room, err := e.ledger.poolHasRoom(rule.pool, size)
			if err != nil {
				return err
			}
			if !room {
				e.outputMu.Lock()
				fmt.Fprintf(os.Stderr, "cv: %q is waiting for pool %q\n", rule.target, rule.pool)
				e.outputMu.Unlock()
				time.Sleep(poolPollInterval)
				continue
			}
		}

		var capLease *Lease
		if !rule.needs.Empty() && !e.dryRun {
			var err error
			if capLease, err = e.acquireCapacity(rule, leaseToken, capQueued); err != nil {
				return err
			}
		}

		var lease *Lease
		if needPool {
			var err error
			if !rule.needs.Empty() {
				lease, err = e.tryAcquirePool(rule, leaseToken)
				if errors.Is(err, errPoolBusy) {
					if capLease != nil {
						if capQueued == 0 {
							capQueued = capLease.QueuedUpMS()
						}
						_ = capLease.Release()
					}
					time.Sleep(poolBackoff)
					if poolBackoff < 2*time.Second {
						poolBackoff *= 2
					}
					continue
				}
			} else {
				lease, err = e.acquirePool(rule, leaseToken)
			}
			if err != nil {
				if capLease != nil {
					_ = capLease.Release()
				}
				return err
			}
		}

		// Acquire semaphore slot to limit concurrent recipes (released before
		// re-queuing if preempted).
		if e.sem != nil {
			e.sem <- struct{}{}
		}
		err := e.executeRecipe(rule, recipeText, fingerprint, scanDiscovered, scan, lease, capLease, leaseToken)
		if e.sem != nil {
			<-e.sem
		}

		poolRevoked := lease != nil && lease.WasRevoked()
		capRevoked := capLease != nil && capLease.WasRevoked()
		poolLapsed := false
		if lease != nil && !poolRevoked {
			select {
			case <-lease.Lost():
				poolLapsed = true
			default:
			}
		}
		capLapsed := false
		if capLease != nil && !capRevoked {
			select {
			case <-capLease.Lost():
				capLapsed = true
			default:
			}
		}

		var relErr error
		if lease != nil {
			relErr = errors.Join(relErr, lease.Release())
		}
		if capLease != nil {
			relErr = errors.Join(relErr, capLease.Release())
		}

		if poolRevoked || capRevoked {
			if relErr != nil {
				return relErr
			}
			e.outputMu.Lock()
			fmt.Fprintf(os.Stderr, "cv: %q was preempted; re-queuing\n", rule.target)
			e.outputMu.Unlock()
			continue
		}
		if poolLapsed {
			err = errors.Join(fmt.Errorf("%q lost its lease on pool %q while its recipe ran", rule.target, rule.pool), err)
		}
		if capLapsed {
			err = errors.Join(fmt.Errorf("%q lost its capacity lease while its recipe ran", rule.target), err)
		}
		return errors.Join(err, relErr)
	}
}

func (e *Executor) ensureLedger() error {
	e.poolOnce.Do(func() {
		if e.poolSizes, e.poolErr = LoadPoolSizes(); e.poolErr == nil {
			e.ledger, e.poolErr = OpenLedger("")
		}
	})
	return e.poolErr
}

// acquireCapacity waits until live machine capacity satisfies rule.needs.
// queuedUpMS, when positive, keeps the waiter's original queue age.
func (e *Executor) acquireCapacity(rule *resolvedRule, token string, queuedUpMS int64) (*Lease, error) {
	if err := e.ensureLedger(); err != nil {
		return nil, err
	}
	src := e.capSource
	if src == nil {
		src = NewMachineCapacity()
	}
	dir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	return e.ledger.AcquireCapacity(&AcquireCapacityArgs{
		LeaseRequest: LeaseRequest{
			Priority:   e.priority,
			Owner:      fmt.Sprintf("%s (%s) in %s", rule.target, rule.needs.String(), dir),
			Token:      token,
			JobID:      CurrentJobID(),
			Preempt:    rule.preempt,
			QueuedUpMS: queuedUpMS,
		},
		Needs:  rule.needs,
		Source: src,
		Waiting: func(reason string) {
			e.outputMu.Lock()
			fmt.Fprintf(os.Stderr, "cv: %q is waiting for capacity (%s)\n", rule.target, reason)
			e.outputMu.Unlock()
		},
		Unavailable: func(endpoint string) {
			e.capWarnOnce.Do(func() {
				e.outputMu.Lock()
				fmt.Fprintf(os.Stderr, "cv: loadmon unavailable at %s; %s\n", endpoint, waitingForCapacityReading)
				e.outputMu.Unlock()
			})
		},
	})
}

// Close releases resources held by the executor (such as its ledger
// connection, if any rule used a pool).
func (e *Executor) Close() error {
	if e.ledger != nil {
		return e.ledger.Close()
	}
	return nil
}

// holdsOwnSlot reports whether this run is inside a command that already
// holds a slot in pool, in which case the rule uses that slot (reentrant.go).
func (e *Executor) holdsOwnSlot(pool string) bool {
	if e.ensureLedger() != nil {
		return false
	}
	return e.ledger.HoldsOwnSlot(pool)
}

// tryAcquirePool takes a slot in the rule's pool only if one is free now.
func (e *Executor) tryAcquirePool(rule *resolvedRule, token string) (*Lease, error) {
	if err := e.ensureLedger(); err != nil {
		return nil, err
	}
	size, ok := e.poolSizes[rule.pool]
	if !ok {
		size = defaultPoolSize
	}
	dir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	return e.ledger.TryAcquire(&AcquireArgs{
		LeaseRequest: LeaseRequest{
			Pool:     rule.pool,
			Priority: e.priority,
			Owner:    fmt.Sprintf("%s in %s", rule.target, dir),
			Token:    token,
			JobID:    CurrentJobID(),
			Preempt:  rule.preempt,
		},
		Size: size,
	})
}

// acquirePool takes a slot in the rule's pool, waiting for one if need be.
func (e *Executor) acquirePool(rule *resolvedRule, token string) (*Lease, error) {
	if err := e.ensureLedger(); err != nil {
		return nil, err
	}
	size, ok := e.poolSizes[rule.pool]
	if !ok {
		size = defaultPoolSize
	}
	dir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	return e.ledger.Acquire(&AcquireArgs{
		LeaseRequest: LeaseRequest{
			Pool:     rule.pool,
			Priority: e.priority,
			Owner:    fmt.Sprintf("%s in %s", rule.target, dir),
			Token:    token,
			JobID:    CurrentJobID(),
			Preempt:  rule.preempt,
		},
		Size: size,
		Waiting: func() {
			e.outputMu.Lock()
			fmt.Fprintf(os.Stderr, "cv: %q is waiting for pool %q\n", rule.target, rule.pool)
			e.outputMu.Unlock()
		},
	})
}

// runLeasedRecipe runs a leased recipe in its own process group with a
// unique token in its shell command line and environment. If any held
// lease lapses or is revoked while the recipe runs, the process group is
// terminated at once; if a [preempt: pause] capacity lease is paused, the
// process group is SIGSTOPped and later SIGCONTed.
func runLeasedRecipe(recipeText string, stdout, stderr io.Writer, env []string, lease *Lease, capLease *Lease, token string) error {
	var poolLost, capLost <-chan struct{}
	if lease != nil {
		poolLost = lease.Lost()
		select {
		case <-poolLost:
			return fmt.Errorf("lease lost before recipe started")
		default:
		}
	}
	if capLease != nil {
		capLost = capLease.Lost()
		select {
		case <-capLost:
			return fmt.Errorf("capacity lease lost before recipe started")
		default:
		}
	}
	// Embed the token in the shell command line and add a trailing `exit $?`
	// so sh does not exec-optimize the last command and erase its own argv.
	// Also pass it in the environment so descendants inherit it.
	fullScript := "set -e\n# cv-lease=" + token + "\n" + recipeText + "\nexit $?"
	cmd := exec.Command("sh", "-c", fullScript)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Env = append(append([]string{}, env...), "CV_LEASE_TOKEN="+token)

	cmd.SysProcAttr = recipeProcAttr()
	if err := cmd.Start(); err != nil {
		return err
	}
	pgid := cmd.Process.Pid
	if lease != nil {
		_ = lease.SetProcess(pgid, pgid)
	}
	if capLease != nil {
		_ = capLease.SetProcess(pgid, pgid)
		capLease.SetPauseCallbacks(
			func() { _ = pauseVerifiedProcessGroup(pgid, token) },
			func() { _ = resumeVerifiedProcessGroup(pgid, token) },
		)
		defer capLease.SetPauseCallbacks(nil, nil)
	}
	untrack := trackRecipe(pgid, token)
	defer untrack()

	done := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-done:
		case <-poolLost:
			_ = killVerifiedProcessGroup(pgid, token, stalledKillGrace)
		case <-capLost:
			_ = killVerifiedProcessGroup(pgid, token, stalledKillGrace)
		}
	}()
	err := cmd.Wait()
	close(done)
	<-watcherDone
	return err
}

// runScan executes the rule's [scan: …] command and parses its stdout in
// the configured format. The output is the cheap pre-pass equivalent of
// what the heavy recipe will discover; it is used to schedule in-graph
// reads before the heavy work runs.
// A scanRecord is a scan's result and what it was computed from, kept in
// the build database so an unchanged scan is not run again (🎯T1.4).
type scanRecord struct {
	hash   string            // the scan command and format
	inputs map[string]string // content hash of each path the scan read
	result []string          // the paths it found
}

// scanCommand returns rule's expanded scan command, and a hash of it and
// its output format.
func (e *Executor) scanCommand(rule *resolvedRule) (cmdText, hash string) {
	vars := e.vars.Clone()
	ruleValues{resolvedRule: rule}.bind(vars)
	cmdText = vars.Expand(rule.scan)
	return cmdText, hashString(cmdText + "\x00" + rule.scanFormat)
}

// recordedScan returns the rule's last scan result if its command is the
// same and nothing it read has changed.
func (e *Executor) recordedScan(rule *resolvedRule, hash string) ([]string, bool) {
	ts := e.state.GetTarget(rule.target)
	if ts == nil || ts.ScanHash == "" || ts.ScanHash != hash {
		return nil, false
	}
	for _, p := range rule.prereqs {
		if _, ok := ts.ScanInputHashes[p]; !ok {
			return nil, false // a prerequisite the last scan did not read
		}
	}
	for p, recorded := range ts.ScanInputHashes {
		if h, err := e.cache.Hash(p); err != nil || h != recorded {
			return nil, false
		}
	}
	return slices.Clone(ts.ScanResult), true
}

func (e *Executor) runScan(rule *resolvedRule, cmdText string) ([]string, error) {
	cmd := exec.Command("sh", "-c", cmdText)
	cmd.Env = e.vars.Environ()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("scan command failed: %w; stderr: %s", err, stderr.String())
	}

	format := rule.scanFormat
	if format == "" {
		format = "gcc"
	}
	return parseDepfileBytes(stdout.Bytes(), format)
}

func (e *Executor) executeRecipe(rule *resolvedRule, recipeText, fingerprint string, scanDiscovered []string, scan *scanRecord, lease, capLease *Lease, leaseToken string) error {
	if !e.dryRun {
		defer trackJobStep(rule.target, rule.floor)()
	}
	// Auto-create parent directories for all targets
	if !rule.isTask {
		for _, t := range rule.targets {
			dir := filepath.Dir(t)
			if dir != "." && dir != "" {
				if !e.dryRun {
					if err := os.MkdirAll(dir, 0o755); err != nil {
						return fmt.Errorf("creating directory %q: %w", dir, err)
					}
				}
			}
		}
	}

	// Allocate and prepare the depfile directory if this rule discovers deps.
	depfilePath := e.depfilePathFor(rule)
	if depfilePath != "" && !e.dryRun {
		if err := os.MkdirAll(filepath.Dir(depfilePath), 0o755); err != nil {
			return fmt.Errorf("creating depfile dir: %w", err)
		}
		// Remove any stale depfile from a prior aborted run; the recipe will
		// recreate it.
		_ = os.Remove(depfilePath)
	}

	// Build banner
	var banner strings.Builder
	fmt.Fprintf(&banner, "cv: building %q\n", rule.target)
	if e.verbose || e.dryRun {
		for _, line := range e.echoedRecipe(rule) {
			fmt.Fprintf(&banner, "  %s\n", line)
		}
	}

	if e.dryRun {
		e.outputMu.Lock()
		fmt.Fprint(os.Stderr, banner.String())
		e.outputMu.Unlock()
		return nil
	}

	// Determine output mode. Serial streams directly. Parallel output in a
	// detached job streams too, each line prefixed with its target, so
	// cv -log and -follow show a running node's output (🎯T4.6); at a
	// terminal, parallel output is buffered and flushed whole when the
	// recipe ends, so recipes' lines do not interleave.
	serial := e.sem != nil && cap(e.sem) == 1
	live := !serial && currentJobID != ""
	var stdout, stderr io.Writer
	var outBuf, errBuf bytes.Buffer
	var outLines, errLines *prefixedLines

	switch {
	case serial:
		e.outputMu.Lock()
		fmt.Fprint(os.Stderr, banner.String())
		e.outputMu.Unlock()
		stdout = os.Stdout
		stderr = os.Stderr
	case live:
		e.outputMu.Lock()
		fmt.Fprint(os.Stderr, banner.String())
		e.outputMu.Unlock()
		prefix := "[" + rule.target + "] "
		outLines = &prefixedLines{prefix: prefix, dst: os.Stdout, mu: &e.outputMu}
		errLines = &prefixedLines{prefix: prefix, dst: os.Stderr, mu: &e.outputMu}
		stdout, stderr = outLines, errLines
	default:
		stdout = &outBuf
		stderr = &errBuf
	}

	// Execute recipe — either directly or under trace, depending on
	// whether the rule asked for traced reads or writes.
	wantTrace := rule.depsFormat == "trace" || rule.writes == "trace"
	var tracedReads, tracedWrites []string
	var err error
	if wantTrace {
		if ok, msg := traceSupported(); !ok {
			return fmt.Errorf("trace mode requested by %q: %s", rule.target, msg)
		}
		tracedReads, tracedWrites, err = runTraced(recipeText, stdout, stderr, e.vars.Environ())
	} else if lease != nil || capLease != nil {
		err = runLeasedRecipe(recipeText, stdout, stderr, e.vars.Environ(), lease, capLease, leaseToken)
	} else {
		fullScript := "set -e\n" + recipeText
		cmd := exec.Command("sh", "-c", fullScript)
		cmd.Stdout = stdout
		cmd.Stderr = stderr
		cmd.Env = e.vars.Environ()
		err = cmd.Run()
	}

	if live {
		outLines.Flush()
		errLines.Flush()
	} else if !serial {
		// Flush buffered output atomically
		e.outputMu.Lock()
		fmt.Fprint(os.Stderr, banner.String())
		outBuf.WriteTo(os.Stdout)
		errBuf.WriteTo(os.Stderr)
		e.outputMu.Unlock()
	}

	if err != nil {
		// Delete partial output on failure (for file targets), unless [keep]
		if !rule.isTask && !rule.keep {
			for _, t := range rule.targets {
				os.Remove(t)
			}
		}
		return fmt.Errorf("recipe for %q failed: %w", rule.target, err)
	}

	// Fold discovered prerequisites (DESIGN.md §11). Sources:
	//   - depfile (depsFormat ∈ {gcc, makefile, msvc, json, lines})
	//   - traced reads (depsFormat == "trace")
	// Soft edges are invalidation-only — never scheduling.
	var discovered []string
	if depfilePath != "" {
		paths, derr := ParseDepfile(depfilePath, rule.depsFormat)
		if derr != nil {
			return fmt.Errorf("parsing depfile %q for %q: %w", depfilePath, rule.target, derr)
		}
		discovered = filterDiscovered(paths, rule)
		// cv owns the depfile; remove it after folding into the DB.
		_ = os.Remove(depfilePath)
	}
	if rule.depsFormat == "trace" && len(tracedReads) > 0 {
		discovered = mergeDiscovered(discovered, filterDiscovered(tracedReads, rule))
	}

	// Envelope verification (DESIGN.md §11): if [reads: <glob>…] is
	// declared, every discovered read must match at least one glob.
	if rule.reads != "" && len(discovered) > 0 {
		if outside := envelopeViolations(rule.reads, discovered); len(outside) > 0 {
			msg := fmt.Sprintf("recipe for %q read paths outside its declared envelope: %s", rule.target, strings.Join(outside, ", "))
			if e.verify {
				return fmt.Errorf("%s (--verify)", msg)
			}
			e.outputMu.Lock()
			fmt.Fprintf(os.Stderr, "cv: warning: %s\n", msg)
			e.outputMu.Unlock()
		}
	}

	// Verification: a discovered read whose path is itself an
	// in-graph target this build can produce, but is not declared
	// as a prerequisite, is a latent ordering race (DESIGN.md §11).
	if len(discovered) > 0 {
		if violations := e.verifyDiscovered(rule, discovered); len(violations) > 0 {
			msg := fmt.Sprintf("recipe for %q read in-graph targets without declaring them as prereqs: %s", rule.target, strings.Join(violations, ", "))
			if e.verify {
				return fmt.Errorf("%s (--verify)", msg)
			}
			e.outputMu.Lock()
			fmt.Fprintf(os.Stderr, "cv: warning: %s\n", msg)
			e.outputMu.Unlock()
		}
	}

	// Union scan-discovered paths into the recorded discovered set. Both
	// flow from the recipe's actual reads (one pre-pass cheap, one post-pass
	// exact); their union is what should invalidate next time.
	if len(scanDiscovered) > 0 {
		discovered = mergeDiscovered(discovered, filterDiscovered(scanDiscovered, rule))
	}

	// Dynamic outputs (DESIGN.md §11): if the rule declares [writes: …],
	// read the producer-emitted manifest (or traced writes) and record
	// them as the discovered output set.
	var discoveredOutputs []string
	if rule.writes == "trace" {
		discoveredOutputs = filterDiscoveredOutputs(tracedWrites, rule)
	} else if rule.writes != "" {
		var werr error
		discoveredOutputs, werr = readWrites(rule)
		if werr != nil {
			return fmt.Errorf("reading writes manifest for %q: %w", rule.target, werr)
		}
	}

	// A successful command is not sufficient evidence for a file rule.
	if !rule.isTask && fingerprint == "" {
		for _, name := range rule.targets {
			if _, err := os.Stat(name); err != nil {
				return fmt.Errorf("recipe for %q did not produce %q: %w", rule.target, name, err)
			}
		}
	}

	// Record successful build for all outputs
	if rule.tracksState() {
		e.state.Record(rule.targets, rule.prereqs, recipeText, fingerprint, rule.once, discovered, discoveredOutputs, e.cache)
		e.state.RecordScan(rule.targets, scan)
		e.checkpoint(rule.once)
	}

	return nil
}

// checkpoint saves the build database part-way through a run, so that work
// already done survives a failed or killed build. A [once] task is saved
// at once, because repeating it repeats a side effect; file rules are saved
// at most every checkpointInterval, because repeating one only costs time.
func (e *Executor) checkpoint(now bool) {
	e.checkpointMu.Lock()
	wait := checkpointInterval - time.Since(e.lastCheckpoint)
	if !now && wait > 0 {
		// Too soon after the last save. Schedule one for the end of the
		// interval, so a rule that finishes just before a long one starts
		// is still saved while the long one runs.
		if !e.checkpointPending {
			e.checkpointPending = true
			time.AfterFunc(wait, func() {
				e.checkpointMu.Lock()
				e.checkpointPending = false
				e.checkpointMu.Unlock()
				e.checkpoint(true)
			})
		}
		e.checkpointMu.Unlock()
		return
	}
	e.lastCheckpoint = time.Now()
	e.checkpointMu.Unlock()

	if err := e.state.Save(e.configSuffix); err != nil {
		e.outputMu.Lock()
		fmt.Fprintf(os.Stderr, "cv: warning: saving build state: %v\n", err)
		e.outputMu.Unlock()
	}
}

// readWrites parses the rule's [writes: <spec>] annotation and reads the
// list of dynamic outputs the recipe produced.
//
// Supported specs:
//
//   - "manifest <path>": the recipe writes a newline-separated list of
//     output paths to <path>. Most flexible, no execution observation.
//
// "trace" is reserved for the future tracing mode and currently rejected.
func readWrites(rule *resolvedRule) ([]string, error) {
	spec := strings.TrimSpace(rule.writes)
	kind, rest, _ := strings.Cut(spec, " ")
	switch kind {
	case "manifest":
		path := strings.TrimSpace(rest)
		if path == "" {
			return nil, fmt.Errorf("[writes: manifest …] requires a path")
		}
		return parseLinesDepfile(readFileOrEmpty(path)), nil
	case "trace":
		return nil, fmt.Errorf("[writes: trace] not implemented yet")
	default:
		return nil, fmt.Errorf("unknown [writes: …] kind %q", kind)
	}
}

func readFileOrEmpty(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}

// mergeDiscovered merges two discovered-path lists, deduplicating in
// first-seen order.
func mergeDiscovered(a, b []string) []string {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, p := range a {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, p := range b {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// depfilePathFor returns the path cv allocates for this rule's depfile, or
// "" if the rule has no [deps: …] annotation. The path mirrors the target
// name under .cv/deps/[config/] so it is inspectable when debugging.
func (e *Executor) depfilePathFor(rule *resolvedRule) string {
	if rule.depsFormat == "" || rule.isTask {
		return ""
	}
	// Use the primary target name; for multi-output rules all outputs share
	// the same recipe and therefore the same depfile.
	base := filepath.Clean(rule.target)
	// Defensive: refuse paths that would escape .cv/deps via .. or absolute
	// paths. Fall back to a flattened name in that case.
	if filepath.IsAbs(base) || strings.HasPrefix(base, "..") {
		base = strings.ReplaceAll(strings.ReplaceAll(base, string(filepath.Separator), "_"), "..", "_")
	}
	parts := []string{stateDir, "deps"}
	if e.configSuffix != "" {
		parts = append(parts, e.configSuffix)
	}
	parts = append(parts, base+".d")
	return filepath.Join(parts...)
}

// verifyDiscovered returns paths in `discovered` that are themselves
// in-graph targets — i.e., paths some rule can produce — but were not
// declared as prereqs on this rule. By the time we reach this check the
// discovered set has already had declared prereqs filtered out, so any
// match here is genuinely undeclared.
func (e *Executor) verifyDiscovered(rule *resolvedRule, discovered []string) []string {
	if e.graph == nil || len(discovered) == 0 {
		return nil
	}
	var bad []string
	for _, p := range discovered {
		if e.graph.HasRuleFor(p) {
			bad = append(bad, p)
		}
	}
	return bad
}

// filterDiscoveredOutputs drops paths that are already declared as
// targets of this rule (those are tracked by the normal output-hash
// machinery, not the discovered-output set).
func filterDiscoveredOutputs(paths []string, rule *resolvedRule) []string {
	if len(paths) == 0 {
		return nil
	}
	declared := make(map[string]bool, len(rule.targets))
	for _, t := range rule.targets {
		declared[filepath.Clean(t)] = true
	}
	out := paths[:0]
	for _, p := range paths {
		if declared[p] {
			continue
		}
		out = append(out, p)
	}
	return out
}

// envelopeViolations returns the subset of `discovered` paths that
// match none of the globs in `envelope` (whitespace-separated).
func envelopeViolations(envelope string, discovered []string) []string {
	globs := strings.Fields(envelope)
	if len(globs) == 0 {
		return nil
	}
	var bad []string
	for _, p := range discovered {
		matched := false
		for _, g := range globs {
			if ok, _ := filepath.Match(g, p); ok {
				matched = true
				break
			}
			// "**" segments match zero or more directories; doubleStarMatch
			// keeps the legacy prefix/suffix shape working.
			if matchStar(g, p) || doubleStarMatch(g, p) {
				matched = true
				break
			}
		}
		if !matched {
			bad = append(bad, p)
		}
	}
	return bad
}

// doubleStarMatch supports the common "dir/**" recursive-glob shape
// that filepath.Match doesn't handle natively.
func doubleStarMatch(pattern, path string) bool {
	const star = "**"
	if !strings.Contains(pattern, star) {
		return false
	}
	prefix, suffix, _ := strings.Cut(pattern, star)
	prefix = strings.TrimRight(prefix, "/")
	suffix = strings.TrimLeft(suffix, "/")
	if prefix != "" && !strings.HasPrefix(path, prefix) {
		return false
	}
	if suffix != "" {
		ok, _ := filepath.Match("*"+suffix, filepath.Base(path))
		return ok
	}
	return true
}

// filterDiscovered drops paths that are already declared prereqs (declared
// edges are hard and tracked separately) and the rule's own outputs.
func filterDiscovered(paths []string, rule *resolvedRule) []string {
	if len(paths) == 0 {
		return nil
	}
	declared := make(map[string]bool, len(rule.prereqs)+len(rule.orderOnlyPrereqs)+len(rule.targets))
	for _, p := range rule.prereqs {
		declared[filepath.Clean(p)] = true
	}
	for _, p := range rule.orderOnlyPrereqs {
		declared[filepath.Clean(p)] = true
	}
	for _, t := range rule.targets {
		declared[filepath.Clean(t)] = true
	}
	out := paths[:0]
	for _, p := range paths {
		if declared[p] {
			continue
		}
		out = append(out, p)
	}
	return out
}

func (e *Executor) expandFingerprint(rule *resolvedRule) string {
	if rule.fingerprint == "" {
		return ""
	}
	vars := e.vars.Clone()
	ruleValues{resolvedRule: rule}.bind(vars)
	return vars.Expand(rule.fingerprint)
}

func (e *Executor) expandRecipe(rule *resolvedRule) string {
	lines := e.recipeLines(rule)
	text := make([]string, len(lines))
	for i, l := range lines {
		text[i] = l.text
	}
	return strings.Join(text, "\n")
}

// echoedRecipe is the recipe as -v and -n show it: lines prefixed @ are
// run but not shown (🎯T2.10).
func (e *Executor) echoedRecipe(rule *resolvedRule) []string {
	var shown []string
	for _, l := range e.recipeLines(rule) {
		if !l.silent {
			shown = append(shown, strings.Split(l.text, "\n")...)
		}
	}
	return shown
}

// The names reserved by the parser are the keys that actually bind
// automatic values. Only recipes have a change list and a depfile.
type ruleValues struct {
	*resolvedRule
	recipeContext    bool
	depfile, changed string
}

var automaticVars = map[string]func(ruleValues) (string, bool){
	"target": func(v ruleValues) (string, bool) { return v.target, true },
	"input": func(v ruleValues) (string, bool) {
		if len(v.prereqs) == 0 {
			return "", false
		}
		return v.prereqs[0], true
	},
	"inputs":  func(v ruleValues) (string, bool) { return strings.Join(v.prereqs, " "), true },
	"stem":    func(v ruleValues) (string, bool) { return v.stem, v.stem != "" },
	"changed": func(v ruleValues) (string, bool) { return v.changed, v.recipeContext },
	"depfile": func(v ruleValues) (string, bool) { return v.depfile, v.depfile != "" },
}

func (values ruleValues) bind(vars *Vars) {
	for name, get := range automaticVars {
		if value, ok := get(values); ok {
			vars.Set(name, value)
		}
	}
	for name, value := range values.captures {
		if _, reserved := automaticVars[name]; !reserved {
			vars.Set(name, value)
		}
	}
}

// A recipeLine is one expanded line of a recipe, with its @ and -
// prefixes applied: - becomes `|| true`, @ keeps it out of the echo.
type recipeLine struct {
	text   string
	silent bool
}

func (e *Executor) recipeLines(rule *resolvedRule) []recipeLine {
	vars := e.vars.Clone()
	// Find changed prerequisites (only normal prereqs)
	var changed []string
	ts := e.state.GetTarget(rule.target)
	for _, p := range rule.prereqs {
		if ts == nil {
			changed = append(changed, p)
			continue
		}
		h, err := e.cache.Hash(p)
		if err != nil || ts.InputHashes[p] != h {
			changed = append(changed, p)
		}
	}
	ruleValues{resolvedRule: rule, recipeContext: true, depfile: e.depfilePathFor(rule), changed: strings.Join(changed, " ")}.bind(vars)

	// A name that was never set used to vanish. Report it once per rule
	// per run, including a cached build and a dry run, and still expand
	// it empty. A variable set to "" is defined and stays quiet.
	vars.undefined = func(name string) {
		id := rule.key
		if id == "" {
			id = strings.Join(rule.targets, " ")
		}
		token := id + "\x00" + name
		e.mu.Lock()
		if e.warned[token] {
			e.mu.Unlock()
			return
		}
		e.warned[token] = true
		e.mu.Unlock()
		fmt.Fprintf(os.Stderr, "cv: warning: recipe for %q uses undefined variable $%s\n", id, name)
	}

	var lines []recipeLine
	for _, line := range rule.recipe {
		ignoreErr, silent := false, false
		l := line
		for len(l) > 0 && (l[0] == '@' || l[0] == '-') {
			if l[0] == '-' {
				ignoreErr = true
			} else {
				silent = true
			}
			l = l[1:]
		}

		expanded := vars.Expand(l)
		if ignoreErr {
			expanded += " || true"
		}
		lines = append(lines, recipeLine{text: expanded, silent: silent})
	}
	return lines
}

// prefixedLines writes each complete line it is given to dst at once,
// prefixed, holding mu so lines from parallel recipes never split each
// other. A partial line waits for its newline, or for Flush.
type prefixedLines struct {
	prefix string
	dst    io.Writer
	mu     *sync.Mutex
	buf    []byte
}

func (w *prefixedLines) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			return len(p), nil
		}
		w.emit(w.buf[:i+1])
		w.buf = w.buf[i+1:]
	}
}

// Flush writes a final line that had no newline.
func (w *prefixedLines) Flush() {
	if len(w.buf) > 0 {
		w.emit(append(w.buf, '\n'))
		w.buf = nil
	}
}

func (w *prefixedLines) emit(line []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, _ = io.WriteString(w.dst, w.prefix)
	_, _ = w.dst.Write(line)
}
