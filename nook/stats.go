package main

import (
	"bufio"
	"net/http"
	"os"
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
	Hostname   string    `json:"hostname"`
	CPUPercent float64   `json:"cpu_percent"`
	MemTotal   uint64    `json:"mem_total"`
	MemUsed    uint64    `json:"mem_used"`
	Disks      []Disk    `json:"disks"`
	RxPerSec   float64   `json:"rx_per_sec"`
	TxPerSec   float64   `json:"tx_per_sec"`
	Uptime     float64   `json:"uptime_seconds"`
	Load       []float64 `json:"load"`
	TempC      *float64  `json:"temp_c"`
}

type Sampler struct {
	mu  sync.RWMutex
	cpu float64
	rx  float64
	tx  float64
}

// startSampler measures CPU and network rates in the background so that
// requests never have to block on a sampling interval.
func startSampler() *Sampler {
	s := &Sampler{}
	go func() {
		pi, pt := readCPU()
		prx, ptx := readNet()
		last := time.Now()
		for range time.Tick(2 * time.Second) {
			i, t := readCPU()
			rx, tx := readNet()
			dt := time.Since(last).Seconds()
			last = time.Now()
			s.mu.Lock()
			if t > pt {
				s.cpu = 100 * (1 - float64(i-pi)/float64(t-pt))
			}
			if dt > 0 && rx >= prx && tx >= ptx {
				s.rx, s.tx = float64(rx-prx)/dt, float64(tx-ptx)/dt
			}
			s.mu.Unlock()
			pi, pt, prx, ptx = i, t, rx, tx
		}
	}()
	return s
}

// readCPU returns idle and total jiffies from the aggregate line of /proc/stat.
func readCPU() (idle, total uint64) {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, 0
	}
	line := strings.SplitN(string(b), "\n", 2)[0]
	f := strings.Fields(line)
	for i, v := range f[1:] {
		n, _ := strconv.ParseUint(v, 10, 64)
		total += n
		if i == 3 || i == 4 { // idle + iowait
			idle += n
		}
	}
	return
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

func readMem() (total, used uint64) {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return
	}
	var avail uint64
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		n, _ := strconv.ParseUint(f[1], 10, 64)
		switch f[0] {
		case "MemTotal:":
			total = n * 1024
		case "MemAvailable:":
			avail = n * 1024
		}
	}
	if total > avail {
		used = total - avail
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
	st := Stats{Disks: readDisks(), TempC: readTemp(), Load: []float64{}}
	st.Hostname, _ = os.Hostname()
	st.MemTotal, st.MemUsed = readMem()
	s.mu.RLock()
	st.CPUPercent, st.RxPerSec, st.TxPerSec = s.cpu, s.rx, s.tx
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
