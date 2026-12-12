// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// Machine capacity gating ([needs: mem=8G cpu=4 disk=10G], DESIGN.md §12).
//
// Rules can declare the free machine capacity they require. Before
// running the recipe, cv waits in priority order on the ledger's
// "sys:capacity" queue until the capacity source (by default loadmon at
// http://127.0.0.1:18746/v1/pressure) reports enough free capacity. On a
// machine without loadmon, cv admits the work and warns once.

package cv

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	defaultLoadmonURL  = "http://127.0.0.1:18746"
	loadmonEnvVar      = "CV_LOADMON_URL"
	loadmonHTTPTimeout = 2 * time.Second
	capacityPoolName   = "sys:capacity"
	// What loadmon's /v1/pressure says: cpu.state is ok or busy,
	// memory.state is ok, warn or critical.
	loadmonCritical   = "critical"
	loadmonBusy       = "busy"
	loadmonMemoryWarn = "warn"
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
	return out, nil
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
	Available  bool    // false when no capacity monitor is answering
	FreeMem    int64   // estimated free RAM in bytes
	FreeDisk   int64   // free disk bytes
	FreeCPU    float64 // estimated free logical CPU cores
	FreeCPUPct float64 // estimated free CPU percentage (0..100)
	Level      string  // pressure level reported by loadmon ("ok", "warm", ...)
	// Brake, when not empty, says why the machine should take no new
	// work now: loadmon reports its memory as critical. (Loadmon's CPU
	// state is only ok or busy, and its disk is not relieved by holding
	// CPU work back.)
	Brake string
	// Busy, when not empty, says why jobs whose cost is not known should
	// wait: loadmon reports the CPU as busy (above its threshold for five
	// minutes) or memory as warn.
	Busy string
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
	if !r.Available || needs.Empty() {
		return true, "", false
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

func (s *loadmonSource) Endpoint() string { return s.baseURL }

type loadmonPressure struct {
	Level string `json:"level"`
	CPU   struct {
		Percent float64 `json:"percent"`
		State   string  `json:"state"`
	} `json:"cpu"`
	Memory struct {
		Percent    float64 `json:"percent"`
		State      string  `json:"state"`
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

	var brake, busy string
	if p.Memory.State == loadmonCritical {
		brake = "loadmon reports memory pressure as critical"
	}
	switch {
	case p.CPU.State == loadmonBusy:
		busy = "loadmon reports the CPU as busy"
	case p.Memory.State == loadmonMemoryWarn:
		busy = "loadmon reports memory pressure as warn"
	}

	return CapacityReading{
		Available:  true,
		Brake:      brake,
		Busy:       busy,
		FreeMem:    freeMem,
		FreeDisk:   p.Disk.FreeBytes,
		FreeCPU:    freeCPU,
		FreeCPUPct: freeCPUPct,
		Level:      p.Level,
	}, nil
}
