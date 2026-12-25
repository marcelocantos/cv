// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// Machine capacity gating ([needs: mem=8G cpu=4 disk=10G], DESIGN.md §12).
//
// Rules can declare the free machine capacity they require. Before
// running the recipe, cv waits in priority order on the ledger's
// "sys:capacity" queue until the capacity source (by default loadmon at
// http://127.0.0.1:18746/v1/pressure) reports enough free capacity.
// Without a fresh reading a job that declared needs waits; it is never
// admitted unchecked. If loadmon stays down, cv falls back to its own
// measurement of host load.

package cv

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultLoadmonURL = "http://127.0.0.1:18746"
	loadmonEnvVar     = "CV_LOADMON_URL"
	capacityPoolName  = "sys:capacity"

	// A loadmon sample older than this is not used for admission.
	defaultCapacityMaxAge = 30 * time.Second
	capacityMaxAgeEnv     = "CV_CAPACITY_MAX_AGE"
	// How long cv waits for loadmon to return before measuring host load
	// itself. Long enough to ride out a restart; short enough that a
	// down monitor does not stall the machine.
	defaultCapacityFallbackAfter = 30 * time.Second
	capacityFallbackAfterEnv     = "CV_CAPACITY_FALLBACK_AFTER"
	hostLoadEnv                  = "CV_HOST_LOAD"

	waitingForCapacityReading = "waiting for capacity reading"
	capacityWaitFile          = "capacity_wait"
)

// CapacityNeeds describes the free machine resources a rule requires
// before starting.
type CapacityNeeds struct {
	MemBytes  int64   // free RAM required (bytes)
	DiskBytes int64   // free disk space required (bytes)
	CPUCores  float64 // free logical CPU cores required
	CPUPct    float64 // alternative: free CPU percentage required (0..100)
}

// Empty reports whether no capacity constraints are set.
func (n CapacityNeeds) Empty() bool {
	return n.MemBytes <= 0 && n.DiskBytes <= 0 && n.CPUCores <= 0 && n.CPUPct <= 0
}

// String formats needs back to a compact human-readable description.
func (n CapacityNeeds) String() string {
	var parts []string
	if n.MemBytes > 0 {
		parts = append(parts, "mem="+formatBytes(n.MemBytes))
	}
	if n.CPUCores > 0 {
		parts = append(parts, fmt.Sprintf("cpu=%g", n.CPUCores))
	}
	if n.CPUPct > 0 {
		parts = append(parts, fmt.Sprintf("cpu=%g%%", n.CPUPct))
	}
	if n.DiskBytes > 0 {
		parts = append(parts, "disk="+formatBytes(n.DiskBytes))
	}
	return strings.Join(parts, " ")
}

// ParseCapacityNeeds parses a `[needs: ...]` specification such as
// "mem=8G cpu=4 disk=20G" or "cpu=50%".
func ParseCapacityNeeds(spec string) (CapacityNeeds, error) {
	var out CapacityNeeds
	fields := strings.Fields(spec)
	if len(fields) == 0 {
		return out, fmt.Errorf("empty [needs:] specification")
	}
	for _, f := range fields {
		key, val, ok := strings.Cut(f, "=")
		if !ok || key == "" || val == "" {
			return out, fmt.Errorf("invalid [needs:] item %q: want key=value (e.g. mem=8G, cpu=4, disk=10G)", f)
		}
		switch strings.ToLower(key) {
		case "mem", "memory":
			b, err := parseByteSize(val)
			if err != nil || b <= 0 {
				return out, fmt.Errorf("invalid memory size %q in [needs:]", val)
			}
			out.MemBytes = b
		case "disk":
			b, err := parseByteSize(val)
			if err != nil || b <= 0 {
				return out, fmt.Errorf("invalid disk size %q in [needs:]", val)
			}
			out.DiskBytes = b
		case "cpu":
			if strings.HasSuffix(val, "%") {
				pct, err := strconv.ParseFloat(strings.TrimSuffix(val, "%"), 64)
				if err != nil || pct <= 0 || pct > 100 || math.IsNaN(pct) {
					return out, fmt.Errorf("invalid cpu percentage %q in [needs:]", val)
				}
				out.CPUPct = pct
			} else {
				cores, err := strconv.ParseFloat(val, 64)
				if err != nil || cores <= 0 || math.IsNaN(cores) || math.IsInf(cores, 0) {
					return out, fmt.Errorf("invalid cpu cores %q in [needs:]", val)
				}
				out.CPUCores = cores
			}
		default:
			return out, fmt.Errorf("unknown resource %q in [needs:]: want mem, cpu, or disk", key)
		}
	}
	if err := out.withinMachine(); err != nil {
		return CapacityNeeds{}, err
	}
	return out, nil
}

// withinMachine rejects a need the machine can never satisfy, so an
// impossible waiter cannot freeze the capacity queue.
func (n CapacityNeeds) withinMachine() error {
	ncpu := float64(max(1, runtime.NumCPU()))
	if n.CPUCores > ncpu {
		return fmt.Errorf("[needs:] cpu=%g exceeds this machine's %g cores", n.CPUCores, ncpu)
	}
	if n.MemBytes > 0 {
		if total := systemTotalMemory(); total > 0 && n.MemBytes > total {
			return fmt.Errorf("[needs:] mem=%s exceeds this machine's %s of memory", formatBytes(n.MemBytes), formatBytes(total))
		}
	}
	if n.DiskBytes > 0 {
		if total := systemTotalDisk(); total > 0 && n.DiskBytes > total {
			return fmt.Errorf("[needs:] disk=%s exceeds this machine's %s of disk", formatBytes(n.DiskBytes), formatBytes(total))
		}
	}
	return nil
}

func parseByteSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty size")
	}
	// Split numeric prefix from unit suffix.
	i := 0
	for i < len(s) && ((s[i] >= '0' && s[i] <= '9') || s[i] == '.') {
		i++
	}
	if i == 0 {
		return 0, fmt.Errorf("no number in %q", s)
	}
	num, err := strconv.ParseFloat(s[:i], 64)
	if err != nil || num < 0 || math.IsNaN(num) || math.IsInf(num, 0) {
		return 0, fmt.Errorf("bad number %q", s[:i])
	}
	unit := strings.ToUpper(strings.TrimSpace(s[i:]))
	var mult float64
	switch unit {
	case "", "B":
		mult = 1
	case "K", "KB", "KIB":
		mult = 1024
	case "M", "MB", "MIB":
		mult = 1024 * 1024
	case "G", "GB", "GIB":
		mult = 1024 * 1024 * 1024
	case "T", "TB", "TIB":
		mult = 1024 * 1024 * 1024 * 1024
	default:
		return 0, fmt.Errorf("unknown size unit %q", unit)
	}
	return int64(num * mult), nil
}

func formatBytes(b int64) string {
	const (
		ki = 1024
		mi = 1024 * ki
		gi = 1024 * mi
	)
	switch {
	case b >= gi:
		return fmt.Sprintf("%.1fG", float64(b)/float64(gi))
	case b >= mi:
		return fmt.Sprintf("%.0fM", float64(b)/float64(mi))
	case b >= ki:
		return fmt.Sprintf("%.0fK", float64(b)/float64(ki))
	default:
		return fmt.Sprintf("%dB", b)
	}
}

// CapacityReading is one snapshot of free machine capacity.
type CapacityReading struct {
	Available  bool          // false when no fresh capacity reading is available
	FreeMem    int64         // estimated free RAM in bytes
	FreeDisk   int64         // free disk bytes
	FreeCPU    float64       // estimated free logical CPU cores
	FreeCPUPct float64       // estimated free CPU percentage (0..100)
	Level      string        // pressure level reported by loadmon ("ok", "warm", ...)
	Age        time.Duration // age of the sample when it was read; 0 if unknown
	TakenAt    time.Time     // when cv obtained this reading; zero if unknown
	FromHost   bool          // true when cv measured host load itself
}

// Fits reports whether r satisfies needs, and if not, a short explanation.
func (r CapacityReading) Fits(needs CapacityNeeds) (bool, string) {
	ok, reason, _ := r.fitsDetail(needs)
	return ok, reason
}

// fitsDetail also reports whether CPU is the only short resource (so
// pausing a CPU-heavy lower-priority holder can help, whereas memory or
// disk shortage requires killing to free).
func (r CapacityReading) fitsDetail(needs CapacityNeeds) (ok bool, reason string, cpuOnlyShort bool) {
	if needs.Empty() {
		return true, "", false
	}
	if !r.Available {
		return false, waitingForCapacityReading, false
	}
	var short []string
	memOrDiskShort := false
	cpuShort := false
	if needs.MemBytes > 0 && r.FreeMem < needs.MemBytes {
		memOrDiskShort = true
		short = append(short, fmt.Sprintf("mem %s free < %s needed", formatBytes(r.FreeMem), formatBytes(needs.MemBytes)))
	}
	if needs.DiskBytes > 0 && r.FreeDisk < needs.DiskBytes {
		memOrDiskShort = true
		short = append(short, fmt.Sprintf("disk %s free < %s needed", formatBytes(r.FreeDisk), formatBytes(needs.DiskBytes)))
	}
	if needs.CPUCores > 0 && r.FreeCPU < needs.CPUCores {
		cpuShort = true
		short = append(short, fmt.Sprintf("cpu %.1f cores free < %g needed", r.FreeCPU, needs.CPUCores))
	}
	if needs.CPUPct > 0 && r.FreeCPUPct < needs.CPUPct {
		cpuShort = true
		short = append(short, fmt.Sprintf("cpu %.0f%% free < %g%% needed", r.FreeCPUPct, needs.CPUPct))
	}
	if len(short) > 0 {
		return false, strings.Join(short, ", "), cpuShort && !memOrDiskShort
	}
	return true, "", false
}

// CapacitySource supplies live machine capacity. Tests substitute their own.
type CapacitySource interface {
	Read() (CapacityReading, error)
	Endpoint() string
}

// loadmonHTTPTimeout bounds one request to loadmon. A test that needs the
// reply raises it.
var loadmonHTTPTimeout = 2 * time.Second

// loadmonSource reads GET /v1/pressure from loadmon.
type loadmonSource struct {
	baseURL  string
	totalMem int64
	totalCPU int
	client   *http.Client
}

// NewLoadmonSource returns the default CapacitySource reading loadmon at
// $CV_LOADMON_URL or http://127.0.0.1:18746.
func NewLoadmonSource() CapacitySource {
	base := os.Getenv(loadmonEnvVar)
	if base == "" {
		base = defaultLoadmonURL
	}
	base = strings.TrimRight(base, "/")
	return &loadmonSource{
		baseURL:  base,
		totalMem: systemTotalMemory(),
		totalCPU: max(1, runtime.NumCPU()),
		client:   &http.Client{Timeout: loadmonHTTPTimeout},
	}
}

// NewMachineCapacity is the source admission uses: loadmon while its
// reading is fresh, then cv's own host-load measurement.
func NewMachineCapacity() CapacitySource {
	return newMachineCapacity(NewLoadmonSource(), hostCapacityReading, time.Now,
		envDuration(capacityMaxAgeEnv, defaultCapacityMaxAge),
		envDuration(capacityFallbackAfterEnv, defaultCapacityFallbackAfter))
}

func envDuration(name string, def time.Duration) time.Duration {
	s := strings.TrimSpace(os.Getenv(name))
	if s == "" {
		return def
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return def
	}
	return d
}

func readingFresh(r CapacityReading, maxAge time.Duration, now time.Time) bool {
	if !r.Available {
		return false
	}
	if r.Age > maxAge {
		return false
	}
	if !r.TakenAt.IsZero() && now.Sub(r.TakenAt) > maxAge {
		return false
	}
	return true
}

// machineCapacity reads loadmon and, when that reading is missing or
// stale for longer than fallbackAfter, substitutes a host-load reading.
type machineCapacity struct {
	primary       CapacitySource
	host          func() CapacityReading
	now           func() time.Time
	maxAge        time.Duration
	fallbackAfter time.Duration

	mu        sync.Mutex
	firstMiss time.Time
}

func newMachineCapacity(primary CapacitySource, host func() CapacityReading, now func() time.Time, maxAge, fallbackAfter time.Duration) *machineCapacity {
	if now == nil {
		now = time.Now
	}
	if host == nil {
		host = hostCapacityReading
	}
	return &machineCapacity{
		primary:       primary,
		host:          host,
		now:           now,
		maxAge:        maxAge,
		fallbackAfter: fallbackAfter,
	}
}

func (s *machineCapacity) Endpoint() string {
	if s.primary != nil {
		return s.primary.Endpoint()
	}
	return "host"
}

func (s *machineCapacity) Read() (CapacityReading, error) {
	now := s.now()
	var reading CapacityReading
	var err error
	if s.primary != nil {
		reading, err = s.primary.Read()
	}
	if err == nil && readingFresh(reading, s.maxAge, now) {
		s.mu.Lock()
		s.firstMiss = time.Time{}
		s.mu.Unlock()
		return reading, nil
	}

	s.mu.Lock()
	if s.firstMiss.IsZero() {
		s.firstMiss = now
	}
	missed := now.Sub(s.firstMiss)
	s.mu.Unlock()

	if missed < s.fallbackAfter {
		return CapacityReading{Available: false, Age: reading.Age, TakenAt: reading.TakenAt}, err
	}
	host := s.host()
	if host.TakenAt.IsZero() {
		host.TakenAt = now
	}
	// Marked even when cv cannot measure host load either: the fallback
	// has started, and that is what the waiter reports.
	host.FromHost = true
	return host, nil
}

// One missed loadmon reading is not an outage: a loaded machine can miss
// the 2 s request now and then. Waiters say loadmon is unavailable only
// once the fallback to host load starts, and say so again when loadmon
// readings return.
func loadmonFallbackMessage(endpoint string) string {
	return fmt.Sprintf("loadmon at %s has had no fresh reading for %s; admitting by host load until it returns",
		endpoint, envDuration(capacityFallbackAfterEnv, defaultCapacityFallbackAfter))
}

func loadmonRecoveredMessage(endpoint string) string {
	return fmt.Sprintf("loadmon readings at %s have returned; admitting by loadmon again", endpoint)
}

func (s *loadmonSource) Endpoint() string { return s.baseURL }

type loadmonPressure struct {
	Level string `json:"level"`
	CPU   struct {
		Percent float64 `json:"percent"`
	} `json:"cpu"`
	Memory struct {
		Percent    float64 `json:"percent"`
		FreeBytes  int64   `json:"free_bytes,omitempty"`  // optional direct override for fakes/future API
		TotalBytes int64   `json:"total_bytes,omitempty"` // optional direct override
	} `json:"memory"`
	Disk struct {
		FreeBytes int64 `json:"free_bytes"`
	} `json:"disk"`
}

func (s *loadmonSource) Read() (CapacityReading, error) {
	ctx, cancel := context.WithTimeout(context.Background(), loadmonHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL+"/v1/pressure", nil)
	if err != nil {
		return CapacityReading{Available: false}, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return CapacityReading{Available: false}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return CapacityReading{Available: false}, fmt.Errorf("loadmon returned HTTP %d", resp.StatusCode)
	}
	var p loadmonPressure
	if err := json.NewDecoder(resp.Body).Decode(&p); err != nil {
		return CapacityReading{Available: false}, err
	}

	age, ok := s.sampleAge()
	if !ok {
		return CapacityReading{Available: false, TakenAt: time.Now()}, nil
	}
	if age > envDuration(capacityMaxAgeEnv, defaultCapacityMaxAge) {
		return CapacityReading{Available: false, Age: age, TakenAt: time.Now()}, nil
	}

	freeCPUPct := math.Max(0, 100.0-p.CPU.Percent)
	freeCPU := float64(s.totalCPU) * freeCPUPct / 100.0

	var freeMem int64
	switch {
	case p.Memory.FreeBytes > 0:
		freeMem = p.Memory.FreeBytes
	case p.Memory.TotalBytes > 0:
		freeMem = int64(float64(p.Memory.TotalBytes) * math.Max(0, 100.0-p.Memory.Percent) / 100.0)
	case s.totalMem > 0:
		freeMem = int64(float64(s.totalMem) * math.Max(0, 100.0-p.Memory.Percent) / 100.0)
	}

	return CapacityReading{
		Available:  true,
		FreeMem:    freeMem,
		FreeDisk:   p.Disk.FreeBytes,
		FreeCPU:    freeCPU,
		FreeCPUPct: freeCPUPct,
		Level:      p.Level,
		Age:        age,
		TakenAt:    time.Now(),
	}, nil
}

type loadmonHealth struct {
	State            string   `json:"state"`
	SampleAgeSeconds *float64 `json:"sample_age_seconds"`
}

// sampleAge reads loadmon's sample age from /v1/health. A missing health
// endpoint, a failed request, a null age, or an empty monitor is no
// reading: treating those as age 0 admitted work against a blank sample.
func (s *loadmonSource) sampleAge() (time.Duration, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), loadmonHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL+"/v1/health", nil)
	if err != nil {
		return 0, false
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, false
	}
	var h loadmonHealth
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil || h.SampleAgeSeconds == nil {
		return 0, false
	}
	if h.State == "empty" {
		return 0, false
	}
	if *h.SampleAgeSeconds < 0 {
		return 0, false
	}
	return time.Duration(*h.SampleAgeSeconds * float64(time.Second)), true
}

// hostCapacityReading is cv's own measure of free machine capacity, used
// when loadmon has been missing or stale long enough to fall back.
func hostCapacityReading() CapacityReading {
	ncpu := max(1, runtime.NumCPU())
	busy, err := hostBusyCores()
	if err != nil {
		return CapacityReading{Available: false}
	}
	freeCPU := math.Max(0, float64(ncpu)-busy)
	freePct := math.Max(0, 100.0*(1.0-busy/float64(ncpu)))
	return CapacityReading{
		Available:  true,
		FreeMem:    systemFreeMemory(),
		FreeDisk:   systemFreeDisk(),
		FreeCPU:    freeCPU,
		FreeCPUPct: freePct,
		Level:      "host",
		TakenAt:    time.Now(),
		FromHost:   true,
	}
}

func hostLoad() (float64, error) {
	return hostBusyCores()
}

// hostBusyCores is how many cores are busy. Tests may set CV_HOST_LOAD to
// a busy-core count. Otherwise cv measures CPU utilisation over about 1 s.
func hostBusyCores() (float64, error) {
	if s := strings.TrimSpace(os.Getenv(hostLoadEnv)); s != "" {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, fmt.Errorf("invalid %s %q", hostLoadEnv, s)
		}
		return v, nil
	}
	return cpuUtilisation()
}

var (
	utilMu   sync.Mutex
	utilAt   time.Time
	utilBusy float64
	utilErr  error
)

func cpuUtilisation() (float64, error) {
	utilMu.Lock()
	defer utilMu.Unlock()
	if !utilAt.IsZero() && time.Since(utilAt) < 2*time.Second {
		return utilBusy, utilErr
	}
	busy1, total1, err := cpuTicks()
	if err != nil {
		utilAt, utilBusy, utilErr = time.Now(), 0, err
		return 0, err
	}
	time.Sleep(time.Second)
	busy2, total2, err := cpuTicks()
	if err != nil {
		utilAt, utilBusy, utilErr = time.Now(), 0, err
		return 0, err
	}
	if total2 <= total1 {
		err = fmt.Errorf("cpu utilisation: no tick progress")
		utilAt, utilBusy, utilErr = time.Now(), 0, err
		return 0, err
	}
	ncpu := float64(max(1, runtime.NumCPU()))
	frac := float64(busy2-busy1) / float64(total2-total1)
	if frac < 0 {
		frac = 0
	}
	if frac > 1 {
		frac = 1
	}
	utilBusy = frac * ncpu
	utilAt, utilErr = time.Now(), nil
	return utilBusy, nil
}

func hostCPUBusyPercent() (float64, error) {
	busy, err := hostBusyCores()
	if err != nil {
		return 0, err
	}
	ncpu := float64(max(1, runtime.NumCPU()))
	return 100 * busy / ncpu, nil
}

func writeCapacityWait(reason string) {
	id := CurrentJobID()
	if id == "" || reason == "" {
		return
	}
	dir, err := jobDir(id)
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, capacityWaitFile), []byte(reason), 0o600)
}

func clearCapacityWait() {
	id := CurrentJobID()
	if id == "" {
		return
	}
	dir, err := jobDir(id)
	if err != nil {
		return
	}
	_ = os.Remove(filepath.Join(dir, capacityWaitFile))
}

func readCapacityWait(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, capacityWaitFile))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}
