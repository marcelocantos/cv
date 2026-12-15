// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// The baseline (🎯T43): a repository's committed expectations for its
// cvfile's rules, in one file beside the cvfile, <cvfile>.baseline.json.
// cv's job history on a machine is the raw data; the baseline is what the
// repository has agreed to, and it changes only by commit, so every change
// is a diff. Per rule it holds:
//
//   - floor and reason: the least the work needs across the machine's
//     cores, and why, declared by a person;
//   - volume: what one unit of work is (tests, states, bytes) and the
//     command that counts it, so time per unit and total time are both
//     tracked: more units never excuse more time on their own;
//   - best and typical: the fastest run seen and the current typical one,
//     each with its time, volume, commit, date and machine, written by
//     cv -baseline;
//   - changes: every loosening (a floor raised, a typical time accepted as
//     slower), with its reason.
//
// It ratchets. cv -baseline tightens freely; it loosens only with
// -reason, which it logs, and cv -baseline-check fails a commit that
// loosens anything without a logged reason. A floor counts only as
// committed (impatience.go).

package cv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// BaselineSuffix is added to the cvfile's name to name its baseline.
const BaselineSuffix = ".baseline.json"

// Baseline is a <cvfile>.baseline.json.
type Baseline struct {
	Rules   map[string]*BaselineRule `json:"rules"`
	Changes []BaselineChange         `json:"changes,omitempty"`
}

// BaselineRule is one rule's committed expectations.
type BaselineRule struct {
	Floor   string           `json:"floor,omitempty"`
	Reason  string           `json:"reason,omitempty"`
	Volume  *VolumeSpec      `json:"volume,omitempty"`
	Best    *Timing          `json:"best,omitempty"`
	Typical *Timing          `json:"typical,omitempty"`
	Changes []BaselineChange `json:"changes,omitempty"`
}

// VolumeSpec says what one unit of the rule's work is and how to count
// the units: a shell command, run in the job's directory, whose output
// starts with the count.
type VolumeSpec struct {
	Measure string `json:"measure"`
	Command string `json:"command"`
}

// Timing is one measured time with what it measured.
type Timing struct {
	Time    string `json:"time"`
	Volume  int64  `json:"volume,omitempty"`
	Runs    int    `json:"runs,omitempty"`
	Commit  string `json:"commit,omitempty"`
	At      string `json:"at,omitempty"`
	Machine string `json:"machine,omitempty"`
}

// BaselineChange records a loosening or a decision on a measured gap.
type BaselineChange struct {
	At     string `json:"at"`
	Field  string `json:"field"`
	From   string `json:"from"`
	To     string `json:"to"`
	Reason string `json:"reason"`
	Target string `json:"target,omitempty"` // acceptance: concrete target(s) that ran
	Step   bool   `json:"step,omitempty"`   // acceptance: the recipe inside a larger job
	Job    string `json:"job,omitempty"`    // acceptance: the job that supplied the measurement
}

func (t *Timing) duration() time.Duration {
	if t == nil {
		return 0
	}
	d, _ := time.ParseDuration(t.Time)
	return d
}

// perUnit is the time per unit of work, or 0 when the volume is unknown.
func (t *Timing) perUnit() time.Duration {
	if t == nil || t.Volume <= 0 {
		return 0
	}
	return t.duration() / time.Duration(t.Volume)
}

// machineClass names the kind of machine a time was measured on; times
// are compared only on the same kind.
func machineClass() string {
	return fmt.Sprintf("%s/%s, %d cores", runtime.GOOS, runtime.GOARCH, runtime.NumCPU())
}

// ParseBaseline reads and checks a baseline: known fields only, durations
// that parse, and a reason with every floor and every change.
func ParseBaseline(data []byte) (*Baseline, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var b Baseline
	if err := dec.Decode(&b); err != nil {
		return nil, err
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		return nil, errors.New("expected one baseline JSON object")
	}
	if err := validateChanges(b.Changes); err != nil {
		return nil, err
	}
	for name, r := range b.Rules {
		if r == nil {
			return nil, fmt.Errorf("rule %q: empty", name)
		}
		if r.Floor != "" {
			if d, err := time.ParseDuration(r.Floor); err != nil || d <= 0 {
				return nil, fmt.Errorf("rule %q: floor %q is not a duration such as 30s", name, r.Floor)
			}
			if strings.TrimSpace(r.Reason) == "" {
				return nil, fmt.Errorf("rule %q: a floor needs its reason: what makes the work need that long", name)
			}
		}
		for _, t := range []*Timing{r.Best, r.Typical} {
			if t != nil && (t.duration() <= 0 || t.Volume < 0 || t.Runs < 0) {
				return nil, fmt.Errorf("rule %q: time must be positive and volume and runs nonnegative", name)
			}
		}
		if v := r.Volume; v != nil && (v.Measure == "" || v.Command == "") {
			return nil, fmt.Errorf("rule %q: volume needs a measure and a command", name)
		}
		if err := validateChanges(r.Changes); err != nil {
			return nil, fmt.Errorf("rule %q: %w", name, err)
		}
	}
	return &b, nil
}

func validateChanges(changes []BaselineChange) error {
	for i, c := range changes {
		if strings.TrimSpace(c.Reason) == "" {
			return fmt.Errorf("change %d (%s %s → %s) has no reason", i+1, c.Field, c.From, c.To)
		}
	}
	return nil
}

// LoadBaseline reads the baseline beside cvfile, or nil when there is
// none.
func LoadBaseline(cvfile string) (*Baseline, error) {
	return loadBaselineFile(cvfile + BaselineSuffix)
}

func loadBaselineFile(path string) (*Baseline, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	b, err := ParseBaseline(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	return b, nil
}

// baselineAt reads the baseline from a commit or tree. A successful tree
// lookup with no entry is the only way to report a missing baseline.
func baselineAt(path, rev string) (*Baseline, error) {
	entry, err := baselineGit(path, "ls-tree", "--format=%(objecttype) %(objectname)", rev, "--", filepath.Base(path))
	if err != nil {
		return nil, err
	}
	if entry == "" {
		return nil, nil
	}
	kind, object, _ := strings.Cut(entry, " ")
	if kind != "blob" {
		return nil, fmt.Errorf("%s at %s is a %s, want a baseline file", filepath.Base(path), rev, kind)
	}
	out, err := baselineGit(path, "cat-file", "blob", object)
	if err != nil {
		return nil, err
	}
	return ParseBaseline([]byte(out))
}

func baselineGit(path string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", filepath.Dir(path), "--literal-pathspecs"}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return "", fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(exit.Stderr)))
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out)), nil
}

// CommittedBaseline returns the baseline cv measures against at HEAD.
func CommittedBaseline(cvfile string) (*Baseline, error) {
	return baselineAt(absPath(cvfile+BaselineSuffix), "HEAD")
}

// floors puts the baseline's floors on the graph's rules, by the rule's
// targets as written. file is the baseline's path.
func (b *Baseline) floors(file string) map[string]*Floor {
	out := map[string]*Floor{}
	if b == nil {
		return out
	}
	for name, r := range b.Rules {
		if r.Floor == "" {
			continue
		}
		d, _ := time.ParseDuration(r.Floor)
		out[name] = &Floor{Min: d, Reason: r.Reason, Rule: name, File: file}
	}
	return out
}

// ApplyBaseline puts the floors on the graph once, from both snapshots.
// A floor starts in a commit. A working copy can tighten it immediately.
func (g *Graph) ApplyBaseline(working, committed *Baseline, path string) {
	path = absPath(path)
	floors := committed.floors(path)
	draft := working.floors(path)
	for rule, floor := range floors {
		next := draft[rule]
		switch {
		case next == nil:
			floor.Note = "the working baseline omits it, so the committed floor applies"
		case next.Min > floor.Min:
			floor.Note = fmt.Sprintf("the working baseline raises it to %s, which counts once committed", FormatDuration(next.Min))
		case next.Min < floor.Min:
			next.Note = fmt.Sprintf("lowered from %s at HEAD", FormatDuration(floor.Min))
			floors[rule] = next
		}
	}
	for i := range g.rules {
		g.rules[i].floor = floors[g.rules[i].key]
	}
	for i := range g.patterns {
		g.patterns[i].floor = floors[g.patterns[i].key]
	}
}

func (b *Baseline) rule(name string) *BaselineRule {
	if b == nil || b.Rules == nil {
		return nil
	}
	return b.Rules[name]
}

// loosenings checks every old expectation and requires a matching new
// entry for each relaxation. Prior entries are an append-only audit log.
func loosenings(old, cur *Baseline) []string {
	return baselineLoosenings(old, cur, false)
}

// A rewritten checkpoint can span several individually logged changes.
// Use a chain only at that boundary. Ordinary commits log their exact diff.
func baselineLoosenings(old, cur *Baseline, allowChain bool) []string {
	var out []string
	if old == nil {
		return nil
	}
	names := make([]string, 0, len(old.Rules))
	for name := range old.Rules {
		names = append(names, name)
	}
	sort.Strings(names)
	top := newChanges(old.Changes, cur.Changes, "baseline", &out)
	for _, name := range names {
		o, n := old.Rules[name], cur.rule(name)
		label := fmt.Sprintf("rule %q", name)
		if n == nil {
			prior, _ := json.Marshal(o)
			if !hasChange(top, BaselineChange{Field: "rule:" + name, From: string(prior), To: "none"}, allowChain) {
				out = append(out, fmt.Sprintf("%s was removed. Log %q from %q to %q in the baseline changes", label, "rule:"+name, string(prior), "none"))
			}
			continue
		}
		entries := newChanges(o.Changes, n.Changes, label, &out)
		var changes []BaselineChange
		od, _ := time.ParseDuration(o.Floor)
		nd, _ := time.ParseDuration(n.Floor)
		if od > 0 && (nd == 0 || nd > od) {
			changes = append(changes, BaselineChange{Field: "floor", From: o.Floor, To: orNone(n.Floor)})
		}
		if o.Reason != "" && n.Reason == "" {
			changes = append(changes, BaselineChange{Field: "reason", From: o.Reason, To: "none"})
		}
		if o.Volume != nil {
			next := VolumeSpec{}
			if n.Volume != nil {
				next = *n.Volume
			}
			if o.Volume.Measure != next.Measure {
				changes = append(changes, BaselineChange{Field: "volume.measure", From: o.Volume.Measure, To: next.Measure})
			}
			if o.Volume.Command != next.Command {
				changes = append(changes, BaselineChange{Field: "volume.command", From: o.Volume.Command, To: next.Command})
			}
		}
		changes = append(changes, timingLoosenings("best", o.Best, n.Best)...)
		changes = append(changes, timingLoosenings("typical", o.Typical, n.Typical)...)
		for _, change := range changes {
			if !hasChange(entries, change, allowChain) {
				out = append(out, fmt.Sprintf("%s: %s %q → %q without a matching change", label, change.Field, change.From, change.To))
			}
		}
	}
	return out
}

func newChanges(old, cur []BaselineChange, label string, problems *[]string) []BaselineChange {
	if len(cur) < len(old) || !slices.Equal(old, cur[:len(old)]) {
		*problems = append(*problems, label+": previous change log entries must be kept intact")
		return nil
	}
	return cur[len(old):]
}

func hasChange(entries []BaselineChange, want BaselineChange, allowChain bool) bool {
	reached := map[string]bool{want.From: true}
	for _, c := range entries {
		if c.Field != want.Field || !reached[c.From] || strings.TrimSpace(c.Reason) == "" {
			continue
		}
		if c.To == want.To {
			return true
		}
		if allowChain {
			reached[c.To] = true
		}
	}
	return false
}

func timingValue(t *Timing) string {
	if t == nil {
		return "none"
	}
	if t.Machine == "" {
		return t.Time
	}
	return t.Time + " on " + t.Machine
}

func timingLoosenings(field string, old, cur *Timing) []BaselineChange {
	if old == nil {
		return nil
	}
	if cur == nil {
		// Removing the entire timing also removes the observation and its provenance.
		data, _ := json.Marshal(old)
		return []BaselineChange{{Field: field, From: string(data), To: "none"}}
	}
	var out []BaselineChange
	if cur.Machine != old.Machine || cur.duration() > old.duration() {
		out = append(out, BaselineChange{Field: field, From: timingValue(old), To: timingValue(cur)})
	}
	if cur.Volume < old.Volume {
		out = append(out, BaselineChange{Field: field + ".volume", From: strconv.FormatInt(old.Volume, 10), To: strconv.FormatInt(cur.Volume, 10)})
	}
	if cur.Runs < old.Runs {
		out = append(out, BaselineChange{Field: field + ".runs", From: strconv.Itoa(old.Runs), To: strconv.Itoa(cur.Runs)})
	}
	if old.Commit != "" && cur.Commit == "" {
		out = append(out, BaselineChange{Field: field + ".commit", From: old.Commit, To: "none"})
	}
	if old.At != "" && cur.At == "" {
		out = append(out, BaselineChange{Field: field + ".at", From: old.At, To: "none"})
	}
	return out
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func orEmpty(b *Baseline) *Baseline {
	if b == nil {
		return &Baseline{}
	}
	return b
}

// countVolume runs a volume command in dir and reads the count its
// output starts with.
func countVolume(dir, command string) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("volume command: %w", err)
	}
	f := strings.Fields(string(out))
	if len(f) == 0 {
		return 0, fmt.Errorf("volume command printed nothing")
	}
	n, err := strconv.ParseInt(f[0], 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("volume command printed %q, not a count", f[0])
	}
	return n, nil
}

// BaselineUpdateArgs configures UpdateBaseline.
type BaselineUpdateArgs struct {
	CVFile string   // the cvfile whose baseline is updated
	Rules  []string // rules to add; the baseline's own rules are always updated
	Reason string   // a reason, which lets slower times in and is logged with them
	Now    time.Time
	Out    *bytes.Buffer // what changed and what was held back
}

// typicalSlack is how much slower than its committed typical time a rule
// may run before cv proposes a new typical: runs vary, and a baseline that
// changed with every wobble would be noise in every diff.
const typicalSlack = 1.25

// UpdateBaseline writes cv's measurements of the cvfile's rules on this
// machine into the baseline beside it: the best run, the typical one, and
// the volume of work now. Faster times go in; a slower typical time, or a
// best on another kind of machine, goes in only with a reason, logged as a
// change. It writes the file only when something changed; committing it is
// the caller's.
func UpdateBaseline(args *BaselineUpdateArgs) error {
	cfg, _ := loadImpatienceConfig()
	path := args.CVFile + BaselineSuffix
	b, err := LoadBaseline(args.CVFile)
	if err != nil {
		return err
	}
	if b == nil {
		b = &Baseline{}
	}
	if b.Rules == nil {
		b.Rules = map[string]*BaselineRule{}
	}
	for _, r := range args.Rules {
		if b.Rules[r] == nil {
			b.Rules[r] = &BaselineRule{}
		}
	}
	dir, err := filepath.Abs(filepath.Dir(args.CVFile))
	if err != nil {
		return err
	}
	home, err := JobsHome()
	if err != nil {
		return err
	}
	machine, commit, today := machineClass(), gitHead(dir), args.Now.Format("2006-01-02")
	changed := false
	say := func(format string, a ...any) { fmt.Fprintf(args.Out, format+"\n", a...) }
	names := make([]string, 0, len(b.Rules))
	for name := range b.Rules {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		r := b.Rules[name]
		runs := readHistory(home, strconv.FormatUint(1<<62, 10), dir, strings.Fields(name), args.Now.Add(-cfg.HistoryWindow))
		if l, err := OpenLedger(""); err == nil {
			ids := make([]string, len(runs))
			for i, run := range runs {
				ids[i] = run.id
			}
			q := l.queuedFor(ids, args.Now)
			l.Close()
			for _, run := range runs {
				run.queued = q[run.id]
			}
		}
		var ok []*pastRun
		for _, run := range runs {
			if run.succeeded() {
				ok = append(ok, run)
			}
		}
		if len(ok) < cfg.MinHistory {
			say("%s: %d successful detached run(s) of `cv %s` here; cv -baseline needs %d (run it with cv -d)", name, len(ok), name, cfg.MinHistory)
			continue
		}
		var volume int64
		if r.Volume != nil {
			if volume, err = countVolume(dir, r.Volume.Command); err != nil {
				return fmt.Errorf("rule %q: %w", name, err)
			}
		}
		// The typical time is of the newest runs, at the volume they
		// recorded, else the volume counted now. The best is one run's,
		// with only what that run recorded: an older run's volume is not
		// today's.
		recent := ok[:min(len(ok), cfg.TrendRuns)]
		var took, volumes []time.Duration
		for _, run := range recent {
			took = append(took, run.took())
			if run.record != nil && run.record.Volume > 0 {
				volumes = append(volumes, time.Duration(run.record.Volume))
			}
		}
		typicalVolume := volume
		if len(volumes) > 0 {
			typicalVolume = int64(medianDuration(volumes))
		}
		typical := &Timing{Time: FormatDuration(medianDuration(took)), Volume: typicalVolume, Runs: len(recent), Commit: shortCommit(commit), At: today, Machine: machine}
		fastest := slices.MinFunc(ok, func(a, b *pastRun) int { return int(a.took() - b.took()) })
		best := &Timing{Time: FormatDuration(fastest.took()), Commit: shortCommit(commitOf(fastest)), At: fastest.created.Format("2006-01-02"), Machine: machine}
		if fastest.record != nil {
			best.Volume = fastest.record.Volume
		}

		recordTiming := func(field string, old, cur *Timing) bool {
			for _, change := range timingLoosenings(field, old, cur) {
				if strings.TrimSpace(args.Reason) == "" {
					say("%s: %s held back: %s → %s needs a reason for %s. Give -reason to log it", name, field, old.Time, cur.Time, change.Field)
					return false
				}
				change.At, change.Reason = today, args.Reason
				r.Changes = append(r.Changes, change)
				say("%s: %s %s → %s, logged with your reason", name, change.Field, change.From, change.To)
			}
			return true
		}
		switch old := r.Best; {
		case old == nil:
			r.Best, changed = best, true
			say("%s: best %s (job %s)", name, best.Time, fastest.id)
		case old.Machine != machine || best.duration() < old.duration():
			if recordTiming("best", old, best) {
				r.Best, changed = best, true
				say("%s: best %s → %s (job %s)", name, old.Time, best.Time, fastest.id)
			}
		}
		switch old := r.Typical; {
		case old == nil:
			r.Typical, changed = typical, true
			say("%s: typical %s over %d runs", name, typical.Time, typical.Runs)
		case old.Machine != machine || typical.duration() < old.duration() || float64(typical.duration()) > typicalSlack*float64(old.duration()):
			if recordTiming("typical", old, typical) {
				r.Typical, changed = typical, true
				say("%s: typical %s → %s", name, old.Time, typical.Time)
			}
		}
		if r.Floor == "" {
			say("%s: no floor: add \"floor\" and \"reason\" for the least the work needs across the cores", name)
		}
	}
	if !changed {
		say("%s: nothing to change", filepath.Base(path))
		return nil
	}
	if err := writeBaseline(path, b); err != nil {
		return err
	}
	say("wrote %s; review the diff and commit it", filepath.Base(path))
	return nil
}

func writeBaseline(path string, b *Baseline) error {
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

// baselineDrift is recent runs measured against the committed baseline.
type baselineDrift struct {
	base             *Timing
	best             *Timing
	recent           time.Duration // median of the newest runs
	runs             int
	volume           int64 // their median volume, or 0
	unitUp, totalUp  bool
	volumeUp         bool
	ratio            float64 // recent total over the baseline's
	unitRatio        float64
	measure, file    string
	reference        string
	basePU, recentPU time.Duration
}

func (d *baselineDrift) level(cfg impatienceConfig) int {
	r := max(d.ratio, d.unitRatio)
	return int(math.Log(r) / math.Log(cfg.DriftRatio))
}

// driftFrom measures the newest TrendRuns successful runs against the
// committed baseline r, on this kind of machine only. Time per unit catches
// code that got slower; total time catches the cost to progress, which
// more units of work do not excuse.
func driftFrom(cfg impatienceConfig, r *BaselineRule, file string, runs []*pastRun, current int64) *baselineDrift {
	if r == nil {
		return nil
	}
	baseTiming, reference := r.Typical, "typical"
	if baseTiming == nil || baseTiming.Machine != machineClass() {
		baseTiming, reference = r.Best, "best"
	}
	if baseTiming == nil || baseTiming.Machine != machineClass() {
		return nil
	}
	var took []time.Duration
	var volumes []time.Duration // counts, held as durations for medianDuration
	for _, run := range runs {
		if !run.succeeded() {
			continue
		}
		took = append(took, run.took())
		if run.record != nil && run.record.Volume > 0 {
			volumes = append(volumes, time.Duration(run.record.Volume))
		}
		if len(took) == cfg.TrendRuns {
			break
		}
	}
	if len(took) < cfg.MinHistory {
		return nil
	}
	d := &baselineDrift{base: baseTiming, best: r.Best, reference: reference, recent: medianDuration(took), runs: len(took), file: filepath.Base(file)}
	switch {
	case len(volumes) > 0:
		d.volume = int64(medianDuration(volumes))
	case current > 0:
		d.volume = current
	}
	if r.Volume != nil {
		d.measure = r.Volume.Measure
	}
	base := baseTiming.duration()
	d.ratio = float64(d.recent) / float64(base)
	// A fixed margin can dwarf a short rule or a small unit of work.
	d.totalUp = d.ratio >= cfg.DriftRatio && d.recent-base >= min(cfg.DriftMargin, base/2)
	if d.basePU = baseTiming.perUnit(); d.basePU > 0 && d.volume > 0 {
		d.recentPU = d.recent / time.Duration(d.volume)
		d.unitRatio = float64(d.recentPU) / float64(d.basePU)
		d.unitUp = d.unitRatio >= cfg.DriftRatio
		d.volumeUp = float64(d.volume) >= cfg.VolumeGrowth*float64(baseTiming.Volume)
	}
	if !d.totalUp && !d.unitUp {
		return nil
	}
	return d
}

func perUnitText(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}

func (w *jobWatch) baselineText(d *baselineDrift) string {
	var b strings.Builder
	fmt.Fprintf(&b, "cv: job %s (%s): its last %d runs took ~%s, %s its committed baseline in %s (%s %s",
		w.id, w.what(), d.runs, FormatDuration(d.recent), times(d.ratio), d.file, d.reference, d.base.Time)
	if d.base.Commit != "" {
		fmt.Fprintf(&b, " at %s", d.base.Commit)
	}
	if d.base.At != "" {
		fmt.Fprintf(&b, " on %s", d.base.At)
	}
	if d.best != nil && d.best != d.base {
		fmt.Fprintf(&b, "; best %s", d.best.Time)
	}
	b.WriteString(").")
	unit := d.measure
	switch {
	case d.unitUp:
		fmt.Fprintf(&b, " Time per unit of work rose from %s to %s per %s, %s: the work itself got slower.", perUnitText(d.basePU), perUnitText(d.recentPU), unit, times(d.unitRatio))
	case d.basePU > 0 && d.volume == 0:
		fmt.Fprintf(&b, " Time per %s is unavailable because measured volume is missing.", unit)
	case d.basePU > 0 && d.volume > d.base.Volume:
		fmt.Fprintf(&b, " Time per %s is flat (%s to %s), but the volume grew from %d to %d. More %ss do not excuse more time: the rise needs its own reason.",
			unit, perUnitText(d.basePU), perUnitText(d.recentPU), d.base.Volume, d.volume, unit)
	}
	if d.volumeUp {
		fmt.Fprintf(&b, " Do the new %ss earn their time? Look for redundant cases, coverage per second, and whether they belong in a slower tier run less often.", unit)
	}
	fmt.Fprintf(&b, " Something doesn't feel right.\nFind what changed before running it again, or accept the new time with `cv -baseline -reason \"why\"`, which logs it in the baseline for review. %s\n%s", usualSuspects, nudgeFooter)
	return b.String()
}
