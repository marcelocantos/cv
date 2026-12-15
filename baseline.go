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
	Rules map[string]*BaselineRule `json:"rules"`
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

// BaselineChange is one loosening, with its reason.
type BaselineChange struct {
	At     string `json:"at"`
	Field  string `json:"field"`
	From   string `json:"from"`
	To     string `json:"to"`
	Reason string `json:"reason"`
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
			if t != nil && t.duration() <= 0 {
				return nil, fmt.Errorf("rule %q: time %q is not a duration", name, t.Time)
			}
		}
		if v := r.Volume; v != nil && (v.Measure == "" || v.Command == "") {
			return nil, fmt.Errorf("rule %q: volume needs a measure and a command", name)
		}
		for i, c := range r.Changes {
			if strings.TrimSpace(c.Reason) == "" {
				return nil, fmt.Errorf("rule %q: change %d (%s %s → %s) has no reason", name, i+1, c.Field, c.From, c.To)
			}
		}
	}
	return &b, nil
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

// baselineAt reads path as committed at rev, or nil when it is not there.
func baselineAt(path, rev string) (*Baseline, error) {
	out, err := exec.Command("git", "-C", filepath.Dir(path), "show", rev+":./"+filepath.Base(path)).Output()
	if err != nil {
		return nil, nil
	}
	return ParseBaseline(out)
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

// ApplyBaseline gives the graph's rules the floors in b, whose file is
// path.
func (g *Graph) ApplyBaseline(b *Baseline, path string) {
	floors := b.floors(absPath(path))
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

// loosenings lists what changed from old to new without a logged reason:
// a floor raised or removed, or a best or typical time made slower on the
// same machine.
func loosenings(old, cur *Baseline) []string {
	var out []string
	if old == nil {
		return nil
	}
	names := make([]string, 0, len(old.Rules))
	for name := range old.Rules {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		o, n := old.Rules[name], cur.rule(name)
		logged := func(field string) bool {
			if n == nil {
				return false
			}
			for _, c := range n.Changes[min(len(o.Changes), len(n.Changes)):] {
				if c.Field == field {
					return true
				}
			}
			return false
		}
		if n == nil {
			if o.Floor != "" || o.Typical != nil {
				out = append(out, fmt.Sprintf("rule %q was removed", name))
			}
			continue
		}
		if o.Floor != "" {
			od, _ := time.ParseDuration(o.Floor)
			nd, _ := time.ParseDuration(n.Floor)
			if (n.Floor == "" || nd > od) && !logged("floor") {
				out = append(out, fmt.Sprintf("rule %q: floor %s → %s with no change logged for it", name, o.Floor, orNone(n.Floor)))
			}
		}
		for _, f := range []struct {
			field  string
			ot, nt *Timing
		}{{"best", o.Best, n.Best}, {"typical", o.Typical, n.Typical}} {
			if f.ot == nil {
				continue
			}
			slower := f.nt == nil || (f.nt.Machine == f.ot.Machine && f.nt.duration() > f.ot.duration())
			if slower && !logged(f.field) {
				nt := "none"
				if f.nt != nil {
					nt = f.nt.Time
				}
				out = append(out, fmt.Sprintf("rule %q: %s time %s → %s with no change logged for it", name, f.field, f.ot.Time, nt))
			}
		}
	}
	return out
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// CheckBaseline checks that the baseline beside cvfile ratchets: against
// its parent, the last commit loosens nothing without a logged reason,
// and neither does the working copy against the last commit. It returns
// what it found, one line each.
func CheckBaseline(cvfile string) ([]string, error) {
	path := absPath(cvfile + BaselineSuffix)
	cur, err := LoadBaseline(cvfile)
	if err != nil {
		return nil, err
	}
	head, err := baselineAt(path, "HEAD")
	if err != nil {
		return nil, fmt.Errorf("%s at HEAD: %w", filepath.Base(path), err)
	}
	parent, err := baselineAt(path, "HEAD~1")
	if err != nil {
		return nil, fmt.Errorf("%s at HEAD~1: %w", filepath.Base(path), err)
	}
	var found []string
	for _, l := range loosenings(parent, orEmpty(head)) {
		found = append(found, "last commit: "+l)
	}
	for _, l := range loosenings(head, orEmpty(cur)) {
		found = append(found, "working copy: "+l)
	}
	return found, nil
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
				say("%s: %v", name, err)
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

		loosen := func(field string, old, cur *Timing) bool {
			if args.Reason == "" {
				say("%s: %s held back: %s → %s is slower; give -reason to accept it, and it is logged", name, field, old.Time, cur.Time)
				return false
			}
			r.Changes = append(r.Changes, BaselineChange{At: today, Field: field, From: old.Time + " on " + old.Machine, To: cur.Time + " on " + cur.Machine, Reason: args.Reason})
			say("%s: %s %s → %s, logged with your reason", name, field, old.Time, cur.Time)
			return true
		}
		switch old := r.Best; {
		case old == nil:
			r.Best, changed = best, true
			say("%s: best %s (job %s)", name, best.Time, fastest.id)
		case old.Machine != machine:
			if loosen("best", old, best) {
				r.Best, changed = best, true
			}
		case best.duration() < old.duration():
			say("%s: best %s → %s (job %s)", name, old.Time, best.Time, fastest.id)
			r.Best, changed = best, true
		}
		switch old := r.Typical; {
		case old == nil:
			r.Typical, changed = typical, true
			say("%s: typical %s over %d runs", name, typical.Time, typical.Runs)
		case old.Machine != machine || float64(typical.duration()) > typicalSlack*float64(old.duration()):
			if loosen("typical", old, typical) {
				r.Typical, changed = typical, true
			}
		case typical.duration() < old.duration():
			say("%s: typical %s → %s", name, old.Time, typical.Time)
			r.Typical, changed = typical, true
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
	if r == nil || r.Typical == nil || r.Typical.Machine != machineClass() {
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
	d := &baselineDrift{base: r.Typical, best: r.Best, recent: medianDuration(took), runs: len(took), file: filepath.Base(file)}
	switch {
	case len(volumes) > 0:
		d.volume = int64(medianDuration(volumes))
	case current > 0:
		d.volume = current
	}
	if r.Volume != nil {
		d.measure = r.Volume.Measure
	}
	base := r.Typical.duration()
	d.ratio = float64(d.recent) / float64(base)
	d.totalUp = d.ratio >= cfg.DriftRatio && d.recent-base >= cfg.DriftMargin
	if d.basePU = r.Typical.perUnit(); d.basePU > 0 && d.volume > 0 {
		d.recentPU = d.recent / time.Duration(d.volume)
		d.unitRatio = float64(d.recentPU) / float64(d.basePU)
		d.unitUp = d.unitRatio >= cfg.DriftRatio && d.recent-base >= cfg.DriftMargin
		d.volumeUp = float64(d.volume) >= cfg.VolumeGrowth*float64(r.Typical.Volume)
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
	fmt.Fprintf(&b, "cv: job %s (%s): its last %d runs took ~%s, %s its committed baseline in %s (typical %s",
		w.id, w.what(), d.runs, FormatDuration(d.recent), times(d.ratio), d.file, d.base.Time)
	if d.base.Commit != "" {
		fmt.Fprintf(&b, " at %s", d.base.Commit)
	}
	if d.base.At != "" {
		fmt.Fprintf(&b, " on %s", d.base.At)
	}
	if d.best != nil {
		fmt.Fprintf(&b, "; best %s", d.best.Time)
	}
	b.WriteString(").")
	unit := d.measure
	switch {
	case d.unitUp:
		fmt.Fprintf(&b, " Time per unit of work rose from %s to %s per %s, %s: the work itself got slower.", perUnitText(d.basePU), perUnitText(d.recentPU), unit, times(d.unitRatio))
	case d.basePU > 0:
		fmt.Fprintf(&b, " Time per %s is flat (%s to %s), but the volume grew from %d to %d. More %ss do not excuse more time: the rise needs its own reason.",
			unit, perUnitText(d.basePU), perUnitText(d.recentPU), d.base.Volume, d.volume, unit)
	}
	if d.volumeUp {
		fmt.Fprintf(&b, " Do the new %ss earn their time? Look for redundant cases, coverage per second, and whether they belong in a slower tier run less often.", unit)
	}
	fmt.Fprintf(&b, " Something doesn't feel right.\nFind what changed before running it again, or accept the new time with `cv -baseline -reason \"why\"`, which logs it in the baseline for review. %s\n%s", usualSuspects, nudgeFooter)
	return b.String()
}
