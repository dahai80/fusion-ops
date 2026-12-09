package hostmetrics

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Host resource self-reporting (issue #35, ops-data flywheel): the API
// server runs on the VPS, samples /proc + statfs, and appends one
// ops_events row (source='ops', event_type='host_metrics') per interval.
// The Mac blackbox probe reads the latest row and applies alert thresholds
// (disk / memory / CPU) through the standard debounce pipeline.

// Metrics is one host sample. Percentages are 0-100, never coerced when
// sampling fails (the row is simply not written and the probe reports the
// reporter as stale).
type Metrics struct {
	CPUUsedPct   float64        `json:"cpu_used_pct"`
	MemUsedPct   float64        `json:"mem_used_pct"`
	MemTotalGB   float64        `json:"mem_total_gb"`
	Disks        []DiskSample   `json:"disks"`
	DiskMinFreeP float64        `json:"disk_min_free_pct"`
	DiskMinFreeG float64        `json:"disk_min_free_gb"`
	SampledAt    string         `json:"sampled_at"`
	PerPath      map[string]float64 `json:"-"`
}

// DiskSample is one mounted path's usage.
type DiskSample struct {
	Path      string  `json:"path"`
	UsedPct   float64 `json:"used_pct"`
	FreeGB    float64 `json:"free_gb"`
	TotalGB   float64 `json:"total_gb"`
}

// Sample collects one host sample on Linux. cpuSampleMillis controls the
// /proc/stat delta window (kept small; the caller runs on a 5m cadence).
// On non-Linux hosts (macOS dev) it returns an error — the loop logs and
// skips, the probe then flags the reporter stale.
func Sample(ctx context.Context, paths []string, cpuSampleMillis int) (Metrics, error) {
	m := Metrics{SampledAt: time.Now().UTC().Format(time.RFC3339), PerPath: map[string]float64{}}
	cpuPct, err := sampleCPU(cpuSampleMillis)
	if err != nil {
		return m, fmt.Errorf("cpu sample: %w", err)
	}
	m.CPUUsedPct = cpuPct

	mem, err := sampleMem()
	if err != nil {
		return m, fmt.Errorf("memory sample: %w", err)
	}
	m.MemUsedPct = mem.usedPct
	m.MemTotalGB = mem.totalGB

	m.Disks = []DiskSample{}
	for _, p := range paths {
		d, err := sampleDisk(p)
		if err != nil {
			slog.Warn("host metrics: disk sample failed", "path", p, "error", err)
			continue
		}
		m.Disks = append(m.Disks, d)
		m.PerPath[p] = d.UsedPct
		if len(m.Disks) == 1 || d.FreeGB < m.DiskMinFreeG {
			m.DiskMinFreeG = d.FreeGB
		}
		if len(m.Disks) == 1 || d.UsedPct > m.DiskMinFreeP {
			m.DiskMinFreeP = d.UsedPct
		}
	}
	if len(m.Disks) == 0 {
		return m, fmt.Errorf("no disk sample succeeded (paths=%v)", paths)
	}
	return m, nil
}

// InsertMetrics persists one sample. Interval 5m at one row = trivial load;
// retention (90d) bounds growth.
func InsertMetrics(ctx context.Context, pool *pgxpool.Pool, m Metrics) error {
	payload, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = pool.Exec(ctx,
		`INSERT INTO ops_events (source, event_type, payload) VALUES ('ops', 'host_metrics', $1::jsonb)`,
		string(payload))
	return err
}

// Loop samples and inserts every interval until ctx is done. Disabled
// cleanly when disabled=true (FUSION_OPS_HOST_METRICS=0).
func Loop(ctx context.Context, pool *pgxpool.Pool, interval time.Duration, paths []string, disabled bool) {
	if disabled {
		slog.Info("host metrics loop disabled")
		return
	}
	if len(paths) == 0 {
		paths = []string{"/"}
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m, err := Sample(ctx, paths, 300)
			if err != nil {
				slog.Error("host metrics sample failed", "error", err)
				continue
			}
			if err := InsertMetrics(ctx, pool, m); err != nil {
				slog.Error("host metrics insert failed", "error", err)
				continue
			}
			slog.Info("host metrics reported",
				"cpu_pct", m.CPUUsedPct, "mem_pct", m.MemUsedPct,
				"disk_min_free_gb", m.DiskMinFreeG, "paths", paths)
		}
	}
}

// --- sampling internals (Linux /proc + statfs) ---

type memSample struct {
	usedPct float64
	totalGB float64
}

func sampleMem() (memSample, error) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return memSample{}, err
	}
	defer f.Close()
	total, available := 0.0, -1.0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		v, err := strconv.ParseFloat(fields[1], 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			total = v
		case "MemAvailable:":
			available = v
		}
	}
	if total <= 0 {
		return memSample{}, fmt.Errorf("meminfo: MemTotal missing")
	}
	if available < 0 {
		return memSample{}, fmt.Errorf("meminfo: MemAvailable missing")
	}
	return memSample{
		usedPct: round1(100 * (total - available) / total),
		totalGB: round1(total / (1024 * 1024)),
	}, nil
}

func sampleDisk(path string) (DiskSample, error) {
	var st unixStatfs
	if err := statfs(path, &st); err != nil {
		return DiskSample{}, err
	}
	total := float64(st.Blocks) * float64(st.Bsize)
	free := float64(st.Bavail) * float64(st.Bsize)
	if total <= 0 {
		return DiskSample{}, fmt.Errorf("statfs %s: zero blocks", path)
	}
	return DiskSample{
		Path:    path,
		UsedPct: round1(100 * (total - free) / total),
		FreeGB:  round1(free / (1024 * 1024 * 1024)),
		TotalGB: round1(total / (1024 * 1024 * 1024)),
	}, nil
}
// delta denominates across all states so a core waking up mid-window does
// not produce a negative or inflated reading.
// sampleCPU diffs two /proc/stat reads to get the busy fraction. The idle
// delta denominates across all states so a core waking up mid-window does
// not produce a negative or inflated reading.
func sampleCPU(sampleMillis int) (float64, error) {
	if sampleMillis < 50 {
		sampleMillis = 50
	}
	first, err := readProcStat()
	if err != nil {
		return 0, err
	}
	time.Sleep(time.Duration(sampleMillis) * time.Millisecond)
	second, err := readProcStat()
	if err != nil {
		return 0, err
	}
	dIdle := float64(second.idle - first.idle)
	dTotal := float64(second.total - first.total)
	if dTotal <= 0 {
		return 0, fmt.Errorf("proc stat: no delta across %dms", sampleMillis)
	}
	busy := 1 - dIdle/dTotal
	if busy < 0 {
		busy = 0
	}
	return round1(100 * busy), nil
}

type cpuTimes struct {
	idle  uint64
	total uint64
}

func readProcStat() (cpuTimes, error) {
	raw, err := os.ReadFile("/proc/stat")
	if err != nil {
		return cpuTimes{}, err
	}
	for _, line := range bytes.Split(raw, []byte("\n")) {
		if !bytes.HasPrefix(line, []byte("cpu ")) {
			continue
		}
		fields := strings.Fields(string(line))
		// cpu user nice system idle iowait irq softirq steal ...
		if len(fields) < 5 {
			return cpuTimes{}, fmt.Errorf("proc stat: short cpu line")
		}
		var vals []uint64
		for _, f := range fields[1:] {
			v, err := strconv.ParseUint(f, 10, 64)
			if err != nil {
				break
			}
			vals = append(vals, v)
		}
		if len(vals) < 4 {
			return cpuTimes{}, fmt.Errorf("proc stat: unparsable cpu line")
		}
		idle := vals[3] + vals[4] // idle + iowait
		total := uint64(0)
		for _, v := range vals {
			total += v
		}
		return cpuTimes{idle: idle, total: total}, nil
	}
	return cpuTimes{}, fmt.Errorf("proc stat: no aggregate cpu line")
}

func round1(v float64) float64 {
	return float64(int(v*10+0.5)) / 10
}
