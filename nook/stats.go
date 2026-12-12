package main

import (
	"bufio"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Disk struct {
	Mount string `json:"mount"`
	FS    string `json:"fs"`
	Total uint64 `json:"total"`
	Used  uint64 `json:"used"`
}

type Stats struct {
	Hostname          string    `json:"hostname"`
	CPUPercent        float64   `json:"cpu_percent"`
	CPUCorePercent    []CPUCore `json:"cpu_cores"`
	CPUCoresAvailable int       `json:"cpu_cores_available"`
	MemTotal          uint64    `json:"mem_total"`
	MemUsed           uint64    `json:"mem_used"`
	SwapTotal         uint64    `json:"swap_total"`
	SwapUsed          uint64    `json:"swap_used"`
	Disks             []Disk    `json:"disks"`
	RxPerSec          float64   `json:"rx_per_sec"`
	TxPerSec          float64   `json:"tx_per_sec"`
	Uptime            float64   `json:"uptime_seconds"`
	Load              []float64 `json:"load"`
	TempC             *float64  `json:"temp_c"`
}

type CPUCore struct {
	Core    int     `json:"core"`
	Percent float64 `json:"percent"`
}

type cpuSample struct {
	core  int
	idle  uint64
	total uint64
}

type Sampler struct {
	mu    sync.RWMutex
	cpu   float64
	cores []CPUCore
	rx    float64
	tx    float64
}

// startSampler measures CPU and network rates in the background so that
// requests never have to block on a sampling interval.
func startSampler() *Sampler {
	s := &Sampler{}
	go func() {
		prevAggregate, prevCores := readCPUSamples()
		prx, ptx := readNet()
		last := time.Now()
		for range time.Tick(2 * time.Second) {
			aggregate, cores := readCPUSamples()
			rx, tx := readNet()
			dt := time.Since(last).Seconds()
			last = time.Now()
			s.mu.Lock()
			if percent, ok := cpuPercent(prevAggregate, aggregate); ok {
				s.cpu = percent
			}
			s.cores = cpuCorePercents(prevCores, cores)
			if dt > 0 && rx >= prx && tx >= ptx {
				s.rx, s.tx = float64(rx-prx)/dt, float64(tx-ptx)/dt
			}
			s.mu.Unlock()
			prevAggregate, prevCores, prx, ptx = aggregate, cores, rx, tx
		}
	}()
	return s
}

func readCPUSamples() (cpuSample, []cpuSample) {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return cpuSample{}, nil
	}
	return parseCPUSamples(b)
}

func parseCPUSamples(data []byte) (cpuSample, []cpuSample) {
	var aggregate cpuSample
	var cores []cpuSample
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || (fields[0] != "cpu" && !strings.HasPrefix(fields[0], "cpu")) {
			continue
		}
		sample := cpuSample{}
		if fields[0] != "cpu" {
			core, err := strconv.Atoi(strings.TrimPrefix(fields[0], "cpu"))
			if err != nil {
				continue
			}
			sample.core = core
		}
		for i, value := range fields[1:] {
			n, err := strconv.ParseUint(value, 10, 64)
			if err != nil {
				n = 0
			}
			sample.total += n
			if i == 3 || i == 4 {
				sample.idle += n
			}
		}
		if fields[0] == "cpu" {
			aggregate = sample
		} else {
			cores = append(cores, sample)
		}
	}
	return aggregate, cores
}

func cpuPercent(previous, current cpuSample) (float64, bool) {
	if current.total <= previous.total || current.idle < previous.idle {
		return 0, false
	}
	totalDelta, idleDelta := current.total-previous.total, current.idle-previous.idle
	if idleDelta > totalDelta {
		return 0, false
	}
	return 100 * float64(totalDelta-idleDelta) / float64(totalDelta), true
}

func cpuCorePercents(previous, current []cpuSample) []CPUCore {
	previousByCore := make(map[int]cpuSample, len(previous))
	for _, sample := range previous {
		previousByCore[sample.core] = sample
	}
	out := make([]CPUCore, 0, len(current))
	for _, sample := range current {
		prev, ok := previousByCore[sample.core]
		if !ok {
			continue
		}
		if percent, ok := cpuPercent(prev, sample); ok {
			out = append(out, CPUCore{Core: sample.core, Percent: percent})
		}
	}
	return out
}

func readNet() (rx, tx uint64) {
	f, err := os.Open("/proc/net/dev")
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		name, rest, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		if name == "lo" || strings.HasPrefix(name, "veth") || strings.HasPrefix(name, "docker") || strings.HasPrefix(name, "br-") {
			continue
		}
		v := strings.Fields(rest)
		if len(v) < 9 {
			continue
		}
		r, _ := strconv.ParseUint(v[0], 10, 64)
		t, _ := strconv.ParseUint(v[8], 10, 64)
		rx += r
		tx += t
	}
	return
}

func readMem() (total, used, swapTotal, swapUsed uint64) {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return
	}
	return parseMemInfo(b)
}

func parseMemInfo(data []byte) (total, used, swapTotal, swapUsed uint64) {
	var avail uint64
	var swapFree uint64
	for _, l := range strings.Split(string(data), "\n") {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		n, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil {
			continue
		}
		switch f[0] {
		case "MemTotal:":
			total = n * 1024
		case "MemAvailable:":
			avail = n * 1024
		case "SwapTotal:":
			swapTotal = n * 1024
		case "SwapFree:":
			swapFree = n * 1024
		}
	}
	if total > avail {
		used = total - avail
	}
	if swapTotal > swapFree {
		swapUsed = swapTotal - swapFree
	}
	return
}

var realFS = map[string]bool{"ext4": true, "ext3": true, "xfs": true, "btrfs": true, "zfs": true, "vfat": true, "exfat": true, "ntfs": true, "ntfs3": true, "f2fs": true, "fuseblk": true}

func readDisks() []Disk {
	b, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	out := []Disk{}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) < 3 || !realFS[f[2]] || seen[f[0]] {
			continue
		}
		seen[f[0]] = true
		var st syscall.Statfs_t
		if syscall.Statfs(f[1], &st) != nil || st.Blocks == 0 {
			continue
		}
		total := uint64(st.Blocks) * uint64(st.Bsize)
		free := uint64(st.Bfree) * uint64(st.Bsize)
		out = append(out, Disk{Mount: f[1], FS: f[2], Total: total, Used: total - free})
	}
	return out
}

func readTemp() *float64 {
	b, err := os.ReadFile("/sys/class/thermal/thermal_zone0/temp")
	if err != nil {
		return nil
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64)
	if err != nil {
		return nil
	}
	c := n / 1000
	return &c
}

func (s *Sampler) handle(w http.ResponseWriter, r *http.Request) {
	st := Stats{Disks: readDisks(), TempC: readTemp(), Load: []float64{}, CPUCoresAvailable: runtime.NumCPU()}
	st.Hostname, _ = os.Hostname()
	st.MemTotal, st.MemUsed, st.SwapTotal, st.SwapUsed = readMem()
	s.mu.RLock()
	st.CPUPercent, st.CPUCorePercent = s.cpu, append([]CPUCore(nil), s.cores...)
	st.RxPerSec, st.TxPerSec = s.rx, s.tx
	s.mu.RUnlock()
	if b, err := os.ReadFile("/proc/uptime"); err == nil {
		st.Uptime, _ = strconv.ParseFloat(strings.Fields(string(b))[0], 64)
	}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		for _, v := range strings.Fields(string(b))[:3] {
			n, _ := strconv.ParseFloat(v, 64)
			st.Load = append(st.Load, n)
		}
	}
	writeJSON(w, 200, st)
}
